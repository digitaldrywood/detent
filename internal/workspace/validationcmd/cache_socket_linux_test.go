package validationcmd

import (
	"crypto/rand"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestBuildCacheSandboxOwnsNetworkNamespace(t *testing.T) {
	const unixEnv = "DETENT_VALIDATION_TEST_ABSTRACT_SOCKET"
	const tcpEnv = "DETENT_VALIDATION_TEST_TCP_SOCKET"
	const marker = "validation-fixture"
	if name := os.Getenv(unixEnv); name != "" {
		if _, err := os.ReadFile("/usr/local/etc/example-service.conf"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("host-only configuration is visible: %v", err)
		}
		if data, err := os.ReadFile("source.txt"); err != nil || string(data) != marker {
			t.Fatalf("validation checkout input = %q, %v", data, err)
		}
		var scratch unix.Statfs_t
		if err := unix.Statfs(".", &scratch); err != nil || scratch.Type != unix.TMPFS_MAGIC ||
			scratch.Blocks == 0 || scratch.Blocks*uint64(scratch.Bsize) > 4<<30 {
			t.Fatalf("validation scratch is not a bounded tmpfs: %+v, %v", scratch, err)
		}
		for _, path := range []string{"/tmp", "/run"} {
			var temp unix.Statfs_t
			if err := unix.Statfs(path, &temp); err != nil || temp.Fsid != scratch.Fsid {
				t.Errorf("%s is outside the validation scratch quota: %v", path, err)
			}
			if err := os.WriteFile(filepath.Join(path, marker), []byte(path), 0o600); err != nil {
				t.Errorf("write validation file at %s: %v", path, err)
			}
		}
		for _, path := range []string{"/", "/dev"} {
			var info unix.Statfs_t
			if err := unix.Statfs(path, &info); err != nil || info.Flags&unix.ST_RDONLY == 0 {
				t.Errorf("validation mount at %s is not read-only: %v", path, err)
			}
		}
		dialer := net.Dialer{}
		for _, peer := range []struct{ network, address string }{
			{network: "tcp4", address: os.Getenv(tcpEnv)},
			{network: "unix", address: name},
		} {
			if conn, err := dialer.DialContext(t.Context(), peer.network, peer.address); err == nil {
				_ = conn.Close()
				t.Errorf("validation reached a host %s listener", peer.network)
				continue
			}
			listener, err := net.Listen(peer.network, peer.address)
			if err != nil {
				t.Errorf("listen on namespace-local %s socket: %v", peer.network, err)
				continue
			}
			t.Cleanup(func() { _ = listener.Close() })
			conn, err := dialer.DialContext(t.Context(), peer.network, listener.Addr().String())
			if err != nil {
				t.Errorf("connect to namespace-local %s service: %v", peer.network, err)
				continue
			}
			_ = conn.Close()
		}
		return
	}
	if testing.Short() {
		t.Skip("requires Bubblewrap and Linux namespaces")
	}
	host, err := net.Listen("unix", "@detent-validation-"+rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcp.Close() })
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pinRoot := t.TempDir()
	scratch := filepath.Join(pinRoot, "validation")
	coverage := filepath.Join(scratch, "coverage")
	checkout := filepath.Join(scratch, "checkout")
	for _, path := range []string{scratch, coverage, checkout} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checkout, "source.txt"), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestBuildCacheSandboxOwnsNetworkNamespace$")
	cmd.Dir = checkout
	cmd.Env = append(os.Environ(), unixEnv+"="+host.Addr().String(), tcpEnv+"="+tcp.Addr().String(), "GOCOVERDIR="+coverage)
	closeSandbox, err := IsolateBuildCache(t.Context(), cmd, "", "", pinRoot, "", scratch, executable)
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.CombinedOutput()
	if err := errors.Join(err, closeSandbox()); err != nil {
		t.Fatalf("sandboxed validation: %v\n%s", err, output)
	}
	if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 2 || entries[0].Name() != "checkout" || entries[1].Name() != "coverage" {
		t.Errorf("validation writes persisted in worker scratch: %v, %v", entries, err)
	}
}
