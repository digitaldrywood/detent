package toolcache

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

const ProgramArgument = "__detent_go_cache"

type cacheRequest struct {
	ID       int64
	Command  string
	ActionID []byte
	OutputID []byte
	BodySize int64
}

type cacheResponse struct {
	ID            int64
	Err           string   `json:",omitempty"`
	KnownCommands []string `json:",omitempty"`
	Miss          bool     `json:",omitempty"`
	OutputID      []byte   `json:",omitempty"`
	Size          int64    `json:",omitempty"`
	DiskPath      string   `json:",omitempty"`
}

const (
	maxCacheOutputSize = (1<<63 - 1) / 4
	maxCacheHitSize    = 128 << 20
	actionRecordFormat = "v1 %x %x %20d %20d\n"
	maxActionRecordLen = 7 + 4*sha256.Size + 2*20
)

type cacheProgram struct {
	cache   *os.Root
	scratch *os.Root
	pins    *os.Root
	pinDir  string
	link    func(string, string) error
	rename  func(string, string) error
}

func RunProgramFromEnvironment(input io.Reader, output io.Writer) error {
	owner := currentBuildPinOwner()
	scratch := os.Getenv("DETENT_WORKER_SCRATCH")
	if path := os.Getenv(PinScratchEnvironment); path != "" && owner.PID > 0 {
		scratch = path
	}
	return runProgram(os.Getenv("GOCACHE"), scratch, owner, input, output)
}

func RunProgram(root string, scratch string, input io.Reader, output io.Writer) error {
	return runProgram(root, scratch, buildPinOwner{}, input, output)
}

func runProgram(root, scratch string, owner buildPinOwner, input io.Reader, output io.Writer) (err error) {
	program, err := openCacheProgram(root, scratch, owner)
	if err != nil {
		return err
	}
	defer func() {
		if !owner.exports && owner.GroupID > 0 && owner.exited() {
			if members, observeErr := procgroup.LiveGroupMembers(owner.GroupID); observeErr == nil && owner.released(members, buildPinOwner{}) {
				err = errors.Join(err, program.scratch.RemoveAll(program.pinDir))
			}
		}
		err = errors.Join(err, program.close())
	}()
	encoder := json.NewEncoder(output)
	if err := encoder.Encode(cacheResponse{KnownCommands: []string{"get", "put", "close"}}); err != nil {
		return fmt.Errorf("write cache capabilities: %w", err)
	}
	reader := bufio.NewReader(input)
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) && len(line) == 0 {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read cache request: %w", err)
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var request cacheRequest
		if err := json.Unmarshal(line, &request); err != nil {
			return fmt.Errorf("decode cache request: %w", err)
		}
		response := cacheResponse{ID: request.ID}
		switch request.Command {
		case "get":
			response = program.get(request.ActionID)
		case "put":
			response, err = program.put(request, reader)
			if err != nil {
				return fmt.Errorf("store cache output: %w", err)
			}
		case "close":
			if owner.PID > 0 && !owner.exports {
				if err := program.scratch.RemoveAll(program.pinDir); err != nil {
					return fmt.Errorf("retire completed build pins: %w", err)
				}
			}
		default:
			return errors.New("unsupported cache command")
		}
		response.ID = request.ID
		if err := encoder.Encode(response); err != nil {
			return fmt.Errorf("write cache response: %w", err)
		}
		if request.Command == "close" {
			return nil
		}
	}
}

func newCacheProgram(root string, scratch string) (*cacheProgram, error) {
	return openCacheProgram(root, scratch, buildPinOwner{})
}

func openCacheProgram(root, scratch string, owner buildPinOwner) (*cacheProgram, error) {
	if !filepath.IsAbs(root) || !filepath.IsAbs(scratch) {
		return nil, errors.New("cache program requires absolute cache and scratch paths")
	}
	cache, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("open managed cache: %w", err)
	}
	dir, err := os.OpenRoot(scratch)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open consumer scratch: %w", err), cache.Close())
	}
	pins, name, err := openConsumerPins(dir, owner)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open consumer cache pins: %w", err), dir.Close(), cache.Close())
	}
	program := &cacheProgram{cache: cache, scratch: dir, pins: pins, pinDir: name, rename: cache.Rename}
	if !independentCachePins {
		program.link = os.Link
	}
	return program, nil
}

func openConsumerPins(dir *os.Root, owner buildPinOwner) (*os.Root, string, error) {
	validationOwner, err := readValidationPinOwner(dir)
	if err != nil {
		return nil, "", fmt.Errorf("read validation pin owner: %w", err)
	}
	name := "go-cache-pins"
	if owner.PID > 0 || validationOwner.PID != 0 {
		builds, err := ensurePinDir(dir, buildPinDirectory, false)
		if err != nil {
			return nil, "", err
		}
		var cleanupErr error
		validation := validationOwner.PID != 0
		if !validation || os.Getenv(validationPinMaintenanceEnvironment) == "" {
			cleanupErr = programPinCleanup(builds, owner, validation)
		}
		if err := errors.Join(cleanupErr, builds.Close()); err != nil {
			slog.Warn("retire abandoned Go build pins", "error", err)
		}
		if validationOwner.PID != 0 && (owner.exports || owner.PID == 0) {
			owner.Identity = validationOwner
			owner.exports = true
		}
		name = filepath.Join(buildPinDirectory, owner.directory())
	}
	pins, err := ensurePinDir(dir, name, owner.PID > 0 && !owner.exports)
	return pins, name, err
}

func programPinCleanup(builds *os.Root, owner buildPinOwner, validationScratch bool) (resultErr error) {
	scan, err := builds.Open(".")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, scan.Close()) }()
	names, err := scan.Readdirnames(pinScanEntries)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if validationScratch {
		names = privateBuildPins(names)
	}
	return retireAbandonedBuildPins(builds, owner, names, nil)
}

func privateBuildPins(names []string) []string {
	return slices.DeleteFunc(names, func(name string) bool {
		owner, ok := parseBuildPinOwner(name)
		return ok && owner.exports
	})
}

func ensurePinDir(dir *os.Root, name string, unique bool) (*os.Root, error) {
	if err := dir.Mkdir(name, 0o700); err != nil && (unique || !errors.Is(err, os.ErrExist)) {
		return nil, err
	}
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("consumer cache pins must be a directory")
	}
	return dir.OpenRoot(name)
}

func (p *cacheProgram) close() error {
	return errors.Join(p.pins.Close(), p.scratch.Close(), p.cache.Close())
}

func cacheName(id []byte, kind string) string {
	key := hex.EncodeToString(id)
	return key[:2] + "/" + key + "-" + kind
}

func (p *cacheProgram) get(action []byte) cacheResponse {
	miss := cacheResponse{Miss: true}
	if len(action) != sha256.Size {
		return miss
	}
	name := cacheName(action, "a")
	data, err := readActionRecord(p.cache, name)
	if err != nil {
		return miss
	}
	var storedAction, output []byte
	var size, stamp int64
	if n, err := fmt.Sscanf(string(data), "v1 %x %x %d %d\n", &storedAction, &output, &size, &stamp); err != nil || n != 4 || !bytes.Equal(action, storedAction) || len(output) != sha256.Size || size < 0 || size > maxCacheHitSize {
		return miss
	}
	outputName := cacheName(output, "d")
	path, err := p.pin(outputName, size, output, nil)
	if err != nil {
		return miss
	}
	now := time.Now()
	for _, entry := range []string{name, outputName} {
		if info, err := p.cache.Lstat(entry); err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) >= time.Hour {
			if err := p.cache.Chtimes(entry, now, now); err != nil && !os.IsNotExist(err) {
				return miss
			}
		}
	}
	return cacheResponse{OutputID: output, Size: size, DiskPath: path}
}

func readActionRecord(cache *os.Root, name string) (data []byte, err error) {
	file, info, err := openRegularCacheEntry(cache, name)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if info.Size() > maxActionRecordLen {
		return nil, errors.New("invalid cache action record file")
	}
	data, err = io.ReadAll(io.LimitReader(file, maxActionRecordLen+1))
	if len(data) > maxActionRecordLen {
		return nil, errors.New("cache action record exceeds size limit")
	}
	return data, err
}

func openRegularCacheEntry(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	entry, err := root.Lstat(name)
	if err != nil || !entry.Mode().IsRegular() {
		return nil, nil, errors.Join(errors.New("cache entry must be a regular file"), err)
	}
	file, err := root.OpenFile(name, os.O_RDONLY|cacheReadFlags, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(entry, info) {
		return nil, nil, errors.Join(errors.New("cache entry changed during open"), err, file.Close())
	}
	return file, info, nil
}

func (p *cacheProgram) pin(name string, size int64, output []byte, file *os.File) (path string, err error) {
	base, _, _ := strings.Cut(filepath.Base(name), ".")
	path = filepath.Join(p.pins.Name(), base)
	if info := p.pinnedOutput(base, size, output); info != nil {
		return path, p.touchCachePin(base, info)
	}
	staged := base + "." + rand.Text()
	defer func() {
		if removeErr := p.pins.Remove(staged); removeErr != nil && !os.IsNotExist(removeErr) {
			err = errors.Join(err, removeErr)
		}
	}()
	if err := p.stagePin(name, staged, size, output, file); err != nil {
		return "", err
	}
	linkErr := p.pins.Link(staged, base)
	if linkErr != nil {
		if info := p.pinnedOutput(base, size, output); info != nil {
			return path, p.touchCachePin(base, info)
		}
		if err := p.pins.Rename(staged, base); err != nil {
			if info := p.pinnedOutput(base, size, output); info != nil {
				return path, p.touchCachePin(base, info)
			}
			return "", errors.Join(linkErr, err)
		}
	}
	return path, nil
}

func (p *cacheProgram) pinnedOutput(name string, size int64, output []byte) os.FileInfo {
	file, info, err := openRegularCacheEntry(p.pins, name)
	if err != nil {
		return nil
	}
	valid := info.Size() == size && outputMatches(file, size, output)
	if err := file.Close(); err != nil || !valid {
		return nil
	}
	return info
}

func outputMatches(file *os.File, size int64, output []byte) bool {
	hash := sha256.New()
	read, err := io.Copy(hash, io.LimitReader(file, size+1))
	return err == nil && read == size && bytes.Equal(hash.Sum(nil), output)
}

func (p *cacheProgram) stagePin(name, staged string, size int64, output []byte, file *os.File) (err error) {
	fromCache := file == nil
	var info os.FileInfo
	if fromCache {
		file, info, err = openRegularCacheEntry(p.cache, name)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, file.Close()) }()
	} else {
		info, err = file.Stat()
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return errors.Join(errors.New("cache output incomplete"), err)
	}
	if p.link == nil {
		if cloned, err := cloneCachePin(file, p.pins, staged, size, output); err != nil || cloned {
			return err
		}
	} else if err := p.link(filepath.Join(p.cache.Name(), name), filepath.Join(p.pins.Name(), staged)); err == nil {
		linked, err := p.pins.Lstat(staged)
		if err == nil && linked.Mode().IsRegular() && os.SameFile(info, linked) {
			if fromCache && !outputMatches(file, size, output) {
				return errors.New("cache output digest mismatch")
			}
			return p.touchCachePin(staged, linked)
		}
		if err := p.pins.Remove(staged); err != nil {
			return err
		}
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	copy, err := p.pins.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	written, writeErr := io.Copy(io.MultiWriter(copy, hash), io.LimitReader(file, size+1))
	if err := errors.Join(writeErr, copy.Close()); err != nil {
		return err
	}
	if written != size || !bytes.Equal(hash.Sum(nil), output) {
		return errors.New("cache output copy incomplete")
	}
	return nil
}

func (p *cacheProgram) touchCachePin(name string, info os.FileInfo) error {
	now := time.Now()
	if now.Sub(info.ModTime()) < time.Hour {
		return nil
	}
	return p.pins.Chtimes(name, now, now)
}

func (p *cacheProgram) put(request cacheRequest, reader *bufio.Reader) (response cacheResponse, err error) {
	if len(request.ActionID) != sha256.Size || len(request.OutputID) != sha256.Size || request.BodySize < 0 || request.BodySize > maxCacheOutputSize {
		return response, errors.New("invalid cache put request")
	}
	name := cacheName(request.OutputID, "d")
	if err := p.cache.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return response, err
	}
	staged := name + "." + rand.Text()
	file, err := p.cache.OpenFile(staged, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return response, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	defer func() {
		if removeErr := p.cache.Remove(staged); removeErr != nil && !os.IsNotExist(removeErr) {
			err = errors.Join(err, removeErr)
		}
	}()
	hash := sha256.New()
	var writeErr error
	var written int64
	if request.BodySize > 0 {
		var opening byte
		for {
			opening, writeErr = reader.ReadByte()
			if writeErr != nil || !strings.ContainsRune(" \r\n\t", rune(opening)) {
				break
			}
		}
		if writeErr == nil && opening != '"' {
			writeErr = errors.New("cache body is not a JSON string")
		}
		if writeErr == nil {
			body := base64.NewDecoder(base64.StdEncoding, io.LimitReader(reader, (request.BodySize+2)/3*4))
			written, writeErr = io.Copy(io.MultiWriter(file, hash), body)
		}
		if writeErr == nil {
			closing, readErr := reader.ReadByte()
			writeErr = readErr
			if writeErr == nil && closing != '"' {
				writeErr = errors.New("cache body is not terminated")
			}
		}
	}
	if writeErr != nil {
		return response, writeErr
	}
	if written != request.BodySize || !bytes.Equal(hash.Sum(nil), request.OutputID) {
		return response, errors.New("cache body does not match output ID and size")
	}
	path, err := p.pin(staged, request.BodySize, request.OutputID, file)
	if err != nil {
		return response, err
	}
	response = cacheResponse{DiskPath: path}
	if err := p.rename(staged, name); err != nil {
		if os.IsNotExist(err) {
			return response, nil
		}
		return response, err
	}
	index := cacheName(request.ActionID, "a")
	if err := p.cache.MkdirAll(filepath.Dir(index), 0o700); err != nil {
		return response, err
	}
	stagedIndex := index + "." + rand.Text()
	defer func() {
		if removeErr := p.cache.Remove(stagedIndex); removeErr != nil && !os.IsNotExist(removeErr) {
			err = errors.Join(err, removeErr)
		}
	}()
	data := fmt.Sprintf(actionRecordFormat, request.ActionID, request.OutputID, request.BodySize, time.Now().UnixNano())
	if err := p.cache.WriteFile(stagedIndex, []byte(data), 0o600); err != nil {
		return response, err
	}
	if err := p.rename(stagedIndex, index); err != nil && !os.IsNotExist(err) {
		return response, err
	}
	return response, nil
}
