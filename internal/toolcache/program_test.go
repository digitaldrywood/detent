package toolcache

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == ProgramArgument {
		if err := RunProgramFromEnvironment(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if err := testenv.ClearGitEnvironment(); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func TestCacheProgramPinsUntilConsumerRelease(t *testing.T) {
	for _, body := range []string{"", "cached output", strings.Repeat("a", 64<<10)} {
		t.Run(fmt.Sprintf("bytes=%d", len(body)), func(t *testing.T) {
			root, scratch, otherScratch := t.TempDir(), t.TempDir(), t.TempDir()
			cache, err := NewManaged(t.Context(), root, filepath.Join(root, "runtime.db"))
			if err != nil {
				t.Fatal(err)
			}
			writer, err := newCacheProgram(root, scratch)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = writer.close() })
			writer.link = os.Link
			action, output := sha256.Sum256([]byte("action")), sha256.Sum256([]byte(body))
			encoded := `"` + base64.StdEncoding.EncodeToString([]byte(body)) + `"` + "\n"
			put, err := writer.put(cacheRequest{ActionID: action[:], OutputID: output[:], BodySize: int64(len(body))}, bufio.NewReader(strings.NewReader(encoded)))
			if err != nil {
				t.Fatal(err)
			}
			reader, err := newCacheProgram(root, otherScratch)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reader.close() })
			reader.link = os.Link
			old := time.Now().Add(-72 * time.Hour)
			for _, name := range []string{cacheName(action[:], "a"), cacheName(output[:], "d")} {
				if err := os.Chtimes(filepath.Join(root, name), old, old); err != nil {
					t.Fatal(err)
				}
			}
			get := reader.get(action[:])
			if get.Miss || !bytes.Equal(get.OutputID, output[:]) || get.Size != int64(len(body)) {
				t.Fatalf("put output could not be read by another build: %#v", get)
			}
			for _, name := range []string{cacheName(action[:], "a"), cacheName(output[:], "d")} {
				if info, err := os.Stat(filepath.Join(root, name)); err != nil || !info.ModTime().After(old) {
					t.Fatalf("build access did not refresh cache access time: %v", err)
				}
			}
			if err := writer.close(); err != nil {
				t.Fatal(err)
			}
			later, err := newCacheProgram(root, scratch)
			if err != nil {
				t.Fatal(err)
			}
			reused := later.get(action[:])
			if err := later.close(); err != nil {
				t.Fatal(err)
			}
			if reused.DiskPath != put.DiskPath || get.DiskPath == put.DiskPath {
				t.Fatal("cache programs must reuse pins within one consumer and isolate pins across consumers")
			}
			now := time.Now()
			at := now.Add(-4 * time.Hour)
			cachePath := filepath.Join(root, cacheName(output[:], "d"))
			if err := os.Chtimes(cachePath, at, at); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(put.DiskPath); err != nil || string(data) != body {
				t.Fatalf("writer output unavailable to caller after close: bytes=%d err=%v", len(data), err)
			}
			if err := os.RemoveAll(scratch); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(put.DiskPath); !os.IsNotExist(err) {
				t.Fatalf("first consumer's release retained its pin: %v", err)
			}
			policy := Policy{MaxBytes: 1}.WithReclaimBytes(int64(len(body)))
			if report, err := cache.Maintain(t.Context(), policy, now); err != nil || report.SizeEvictedBytes != 0 {
				t.Fatalf("trim evicted pinned output: %#v %v", report, err)
			}
			if data, err := os.ReadFile(get.DiskPath); err != nil || string(data) != body {
				t.Fatalf("other consumer lost its output: bytes=%d err=%v", len(data), err)
			}
			if _, err := os.Stat(cachePath); err != nil {
				t.Fatalf("cache entry was evicted while pinned: %v", err)
			}
			if err := reader.close(); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(otherScratch); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(get.DiskPath); !os.IsNotExist(err) {
				t.Fatalf("last consumer's release retained its pin: %v", err)
			}
			if report, err := cache.Maintain(t.Context(), policy, now); err != nil || report.SizeEvictedBytes != int64(len(body)) {
				t.Fatalf("trim did not account for released cache entry: %#v %v", report, err)
			}
			if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
				t.Fatalf("released output retained: %v", err)
			}
		})
	}
}

func TestCacheProgramProtocol(t *testing.T) {
	t.Run("missing consumer owner", func(t *testing.T) {
		var result bytes.Buffer
		if err := RunProgram(t.TempDir(), "", strings.NewReader(""), &result); err == nil {
			t.Fatal("cache program started without owned scratch")
		}
		if result.Len() != 0 {
			t.Fatal("cache program advertised capabilities without owned scratch")
		}
	})
	for _, test := range []struct {
		name       string
		buildOwned bool
		close      bool
	}{
		{name: "export on EOF"},
		{name: "export on close", close: true},
		{name: "interrupted build retains pins for scratch owner", buildOwned: true},
		{name: "completed build releases pins", buildOwned: true, close: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, scratch := t.TempDir(), t.TempDir()
			body := []byte("streamed output")
			action, output := sha256.Sum256([]byte("action")), sha256.Sum256(body)
			var input, result bytes.Buffer
			encoder := json.NewEncoder(&input)
			for _, request := range []cacheRequest{
				{ID: 1, Command: "get", ActionID: action[:]},
				{ID: 2, Command: "put", ActionID: action[:], OutputID: output[:], BodySize: int64(len(body))},
				{ID: 3, Command: "get", ActionID: action[:]},
			} {
				if err := encoder.Encode(request); err != nil {
					t.Fatal(err)
				}
				if request.Command == "put" {
					if err := encoder.Encode(body); err != nil {
						t.Fatal(err)
					}
				}
			}
			if test.close {
				if err := encoder.Encode(cacheRequest{ID: 4, Command: "close"}); err != nil {
					t.Fatal(err)
				}
			}
			var owner buildPinOwner
			if test.buildOwned {
				owner = buildPinOwner{Identity: procgroup.Identity{PID: os.Getpid(), StartedAt: time.Now()}, caller: os.Getppid()}
			}
			if err := runProgram(root, scratch, owner, &input, &result); err != nil {
				t.Fatal(err)
			}
			decoder := json.NewDecoder(&result)
			for id := range 4 {
				var response cacheResponse
				if err := decoder.Decode(&response); err != nil {
					t.Fatal(err)
				}
				if response.ID != int64(id) || id == 0 && strings.Join(response.KnownCommands, ",") != "get,put,close" || id == 1 && !response.Miss || id == 3 && (response.Miss || !bytes.Equal(response.OutputID, output[:])) {
					t.Fatalf("response %d: %#v", id, response)
				}
				if id == 2 || id == 3 {
					data, err := os.ReadFile(response.DiskPath)
					if test.buildOwned && test.close {
						if !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("response %d retained pins after build close: %v", id, err)
						}
					} else if err != nil || !bytes.Equal(data, body) {
						t.Fatalf("response %d output unavailable to the scratch owner: bytes=%d err=%v", id, len(data), err)
					}
				}
			}
		})
	}
}

func TestCacheProgramGoBuild(t *testing.T) {
	root, module, scratch := t.TempDir(), t.TempDir(), t.TempDir()
	cache, err := NewManaged(t.Context(), root, filepath.Join(root, "runtime.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".detent-process-pins"), []byte("unrelated cache metadata"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"go.mod": "module example.test/cache\ngo 1.26\n", "value.go": "package fixture\nconst Value = 42\n"} {
		if err := os.WriteFile(filepath.Join(module, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var managedExport string
	for build, native := range []bool{false, false, true, true, false} {
		cmd := exec.CommandContext(t.Context(), "go", "build", "-x", "-o", filepath.Join(module, "output.a"), ".")
		cmd.Dir = module
		variables := ManagedEnvironment(cache.WithContext(t.Context()))
		if variables == nil {
			t.Fatal("managed cache environment is missing")
		}
		if native {
			variables["GOCACHEPROG"] = ""
		}
		variables["GOCOVERDIR"] = t.TempDir()
		variables["GOENV"], variables["GOFLAGS"], variables["GOWORK"], variables["GOTOOLCHAIN"] = "off", "", "off", "local"
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: variables})
		procgroup.SetTempDir(cmd, scratch)
		procgroup.Configure(t.Context(), cmd)
		t.Cleanup(func() {
			if err := procgroup.Cleanup(procgroup.GroupID(cmd)); err != nil {
				t.Error(err)
			}
		})
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Go build using managed cache failed: %v\n%s", err, output)
		}
		if compiled := bytes.Contains(output, []byte(" -pack ")); compiled != (build == 0) {
			t.Fatalf("build %d: compiled=%t, expected cached reuse after first build\n%s", build, compiled, output)
		}
		if data, err := os.ReadFile(filepath.Join(module, "output.a")); err != nil || !bytes.HasPrefix(data, []byte("!<arch>\n")) {
			t.Fatalf("Go build did not produce a package archive: bytes=%d err=%v", len(data), err)
		}
		list := exec.CommandContext(t.Context(), "go", "list", "-export", "-f", "{{.Export}}", ".")
		list.Dir = module
		variables["GOCOVERDIR"] = t.TempDir()
		procgroup.SetEnvironment(list, procgroup.Environment{Variables: variables})
		procgroup.SetTempDir(list, scratch)
		otherTemp := t.TempDir()
		procgroup.SetEnvironment(list, procgroup.Environment{Variables: map[string]string{
			"TMPDIR": otherTemp, "TMP": otherTemp, "TEMP": otherTemp,
		}})
		procgroup.Configure(t.Context(), list)
		t.Cleanup(func() {
			if err := procgroup.Cleanup(procgroup.GroupID(list)); err != nil {
				t.Error(err)
			}
		})
		exports, err := list.Output()
		if err != nil {
			t.Fatalf("Go list using managed cache failed: %v", err)
		}
		path := strings.TrimSpace(string(exports))
		if data, err := os.ReadFile(path); err != nil || !bytes.HasPrefix(data, []byte("!<arch>\n")) {
			t.Fatalf("Go list export unavailable to caller after process exit: bytes=%d err=%v", len(data), err)
		}
		if !native {
			owner, err := filepath.EvalSymlinks(scratch)
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := filepath.EvalSymlinks(path)
			relative, relErr := filepath.Rel(owner, resolved)
			if err != nil || relErr != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				t.Fatalf("Go list export is outside consumer-owned scratch: %q, %v", path, err)
			}
			managedExport = path
		}
	}
	consumer := t.TempDir()
	importConfig := filepath.Join(consumer, "importcfg")
	if err := os.WriteFile(importConfig, []byte("packagefile example.test/cache="+managedExport+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(consumer, "use.go"), []byte("package use\nimport fixture \"example.test/cache\"\nconst Value = fixture.Value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	compile := exec.CommandContext(t.Context(), "go", "tool", "compile", "-importcfg", importConfig, "use.go")
	compile.Dir = consumer
	procgroup.SetEnvironment(compile, procgroup.Environment{Variables: map[string]string{
		"GOENV": "off", "GOWORK": "off", "GOFLAGS": "", "GOTOOLCHAIN": "local", "GOCACHE": root, "GOCACHEPROG": "",
	}})
	procgroup.SetTempDir(compile, scratch)
	procgroup.Configure(t.Context(), compile)
	result, err := compile.CombinedOutput()
	if err := errors.Join(err, procgroup.Cleanup(procgroup.GroupID(compile))); err != nil {
		t.Fatalf("downstream compiler could not read export after Go list exited: %v\n%s", err, result)
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	if err := os.WriteFile(filepath.Join(module, "value.go"), []byte("package fixture\nconst Value = 43\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(module, "different.a")
	goExecutable, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	versionedGo := filepath.Join(t.TempDir(), runtime.Version())
	if err := os.Symlink(goExecutable, versionedGo); err != nil {
		t.Fatal(err)
	}
	build := exec.CommandContext(t.Context(), versionedGo, "-C", module, "build", "-o", archive, ".")
	build.Dir = module
	variables := ManagedEnvironment(cache.WithContext(t.Context()))
	variables["GOCOVERDIR"] = t.TempDir()
	variables["GOENV"], variables["GOFLAGS"], variables["GOWORK"], variables["GOTOOLCHAIN"] = "off", "", "off", "local"
	procgroup.SetEnvironment(build, procgroup.Environment{Variables: variables})
	procgroup.SetTempDir(build, scratch)
	procgroup.Configure(t.Context(), build)
	result, err = build.CombinedOutput()
	if err := errors.Join(err, procgroup.Cleanup(procgroup.GroupID(build))); err != nil {
		t.Fatalf("independent build failed: %v\n%s", err, result)
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	outputID := sha256.Sum256(data)
	finishedEntry := filepath.Join(root, cacheName(outputID[:], "d"))
	if _, err := os.Stat(finishedEntry); err != nil {
		t.Fatalf("independent build did not cache its export: %v", err)
	}
	if _, err := cache.Maintain(t.Context(), Policy{MaxBytes: 1}, time.Now().Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(finishedEntry); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("finished build still pins its export while worker scratch persists: %v", err)
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Fatalf("worker scratch removed: %v", err)
	}
	if data, err := os.ReadFile(managedExport); err != nil || !bytes.HasPrefix(data, []byte("!<arch>\n")) {
		t.Fatalf("trim removed the active consumer's export: bytes=%d err=%v", len(data), err)
	}
}

func TestCacheProgramCacheHitSizeLimits(t *testing.T) {
	const body = "cached output"
	for _, tt := range []struct {
		name             string
		archiveBytes     int64
		extraRecordBytes int64
		wantMiss         bool
	}{
		{name: "full length valid record", archiveBytes: int64(len(body))},
		{name: "oversized archive", archiveBytes: (128 << 20) + 1, wantMiss: true},
		{name: "oversized action record", archiveBytes: int64(len(body)), extraRecordBytes: 1 << 20, wantMiss: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			program, err := newCacheProgram(t.TempDir(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := program.close(); err != nil {
					t.Error(err)
				}
			})
			action, output := sha256.Sum256([]byte("cache hit action")), sha256.Sum256([]byte(body))
			index, archive := cacheName(action[:], "a"), cacheName(output[:], "d")
			for _, name := range []string{index, archive} {
				if err := program.cache.MkdirAll(filepath.Dir(name), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			record := fmt.Sprintf("v1 %x %x %20d %20d\n", action, output, tt.archiveBytes, int64(-1<<63))
			for _, fixture := range []struct {
				name, data string
				size       int64
			}{
				{index, record, int64(len(record)) + tt.extraRecordBytes},
				{archive, body, tt.archiveBytes},
			} {
				file, err := program.cache.OpenFile(fixture.name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				_, writeErr := file.WriteString(fixture.data)
				if err := errors.Join(writeErr, file.Truncate(fixture.size), file.Close()); err != nil {
					t.Fatal(err)
				}
			}
			if tt.wantMiss {
				program.link = func(string, string) error {
					t.Fatal("oversized cache hit reached pinning and verification")
					return errors.New("unreachable")
				}
			}
			response := program.get(action[:])
			if response.Miss != tt.wantMiss {
				t.Fatalf("cache hit response = %#v, want miss=%t", response, tt.wantMiss)
			}
			if !tt.wantMiss {
				if data, err := os.ReadFile(response.DiskPath); err != nil || string(data) != body {
					t.Fatalf("valid action record did not return readable output: %q %v", data, err)
				}
			}
		})
	}
}

func TestCacheProgramPinSurvivesLinkFailureAndEviction(t *testing.T) {
	for _, tt := range []struct {
		name    string
		evict   bool
		publish bool
		replace string
	}{
		{name: "copy"},
		{name: "copy with concurrent eviction", evict: true},
		{name: "copy with concurrent publisher", publish: true},
		{name: "same-size pin replacement before get", replace: "get"},
		{name: "same-size pin replacement before put", replace: "put"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, scratch := t.TempDir(), t.TempDir()
			cache, err := NewManaged(t.Context(), root, filepath.Join(root, "runtime.db"))
			if err != nil {
				t.Fatal(err)
			}
			writerScratch := t.TempDir()
			writer, err := newCacheProgram(root, writerScratch)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.close()
			body := "active output"
			action, output := sha256.Sum256([]byte("action")), sha256.Sum256([]byte(body))
			request := cacheRequest{ActionID: action[:], OutputID: output[:], BodySize: int64(len(body))}
			encoded := `"` + base64.StdEncoding.EncodeToString([]byte(body)) + `"` + "\n"
			if _, err := writer.put(request, bufio.NewReader(strings.NewReader(encoded))); err != nil {
				t.Fatal(err)
			}
			if err := writer.close(); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(writerScratch); err != nil {
				t.Fatal(err)
			}
			reader, err := newCacheProgram(root, scratch)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.close()
			if tt.replace != "" {
				pin := filepath.Base(cacheName(output[:], "d"))
				if err := reader.pins.WriteFile(pin, bytes.Repeat([]byte("x"), len(body)), 0o600); err != nil {
					t.Fatal(err)
				}
				if tt.replace == "put" {
					response, err := reader.put(request, bufio.NewReader(strings.NewReader(encoded)))
					if err != nil {
						t.Fatal(err)
					}
					if data, err := os.ReadFile(response.DiskPath); err != nil || string(data) != body {
						t.Fatalf("put returned a substituted pin: %q %v", data, err)
					}
					return
				}
			}
			old := time.Now().Add(-26 * time.Hour)
			if err := os.Chtimes(filepath.Join(root, cacheName(output[:], "d")), old, old); err != nil {
				t.Fatal(err)
			}
			var published os.FileInfo
			reader.link = func(_, _ string) error {
				if tt.evict {
					if _, err := cache.Maintain(t.Context(), Policy{MaxBytes: 1}, time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				if tt.publish {
					peer, err := newCacheProgram(root, scratch)
					if err != nil {
						t.Fatal(err)
					}
					defer peer.close()
					peer.link = func(_, _ string) error { return errors.New("hard links unavailable") }
					response := peer.get(action[:])
					published, err = os.Stat(response.DiskPath)
					if err != nil || response.Miss {
						t.Fatalf("concurrent producer did not publish a pin: %v", err)
					}
				}
				return errors.New("hard links unavailable")
			}
			get := reader.get(action[:])
			if get.Miss {
				t.Fatal("link failure lost an output already open by the active build")
			}
			if err := os.Chtimes(filepath.Join(root, cacheName(output[:], "d")), old, old); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if _, err := cache.Maintain(t.Context(), Policy{MaxBytes: 1}, time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, cacheName(output[:], "d"))); !os.IsNotExist(err) {
				t.Fatalf("unlinked cache output retained: %v", err)
			}
			if data, err := os.ReadFile(get.DiskPath); err != nil || string(data) != body {
				t.Fatalf("active output lost after cache eviction: %q %v", data, err)
			}
			if tt.publish {
				info, err := os.Stat(get.DiskPath)
				if err != nil || !os.SameFile(published, info) {
					t.Fatalf("concurrent publisher's pin was replaced: %v", err)
				}
			}
			files, err := os.ReadDir(filepath.Dir(get.DiskPath))
			if err != nil || len(files) != 1 {
				t.Fatalf("copy left staged pins: %v %v", files, err)
			}
		})
	}
}
