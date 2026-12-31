package aquarun

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestSSHRunWithRetryRetriesOnceOnStaleControlSocket(t *testing.T) {
	calls := 0
	dropped := 0
	out, err := sshRunWithRetry(
		context.Background(),
		func(context.Context) ([]byte, error) {
			calls++
			if calls == 1 {
				return []byte("Control socket connect(/Users/a/.cache/aquarun/ssh/cm-123.sock): Connection refused"), errors.New("exit status 255")
			}
			return []byte("ok"), nil
		},
		func() bool {
			dropped++
			return true
		},
	)
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if string(out) != "ok" {
		t.Fatalf("unexpected output %q", string(out))
	}
	if calls != 2 || dropped != 1 {
		t.Fatalf("expected 2 calls and 1 socket drop, got calls=%d dropped=%d", calls, dropped)
	}
}

func TestSSHRunWithRetryDoesNotRetryOnRemoteCommandFailure(t *testing.T) {
	calls := 0
	dropped := 0
	_, err := sshRunWithRetry(
		context.Background(),
		func(context.Context) ([]byte, error) {
			calls++
			return []byte("launchctl bootstrap gui/501: Input/output error"), errors.New("exit status 5")
		},
		func() bool {
			dropped++
			return true
		},
	)
	if err == nil {
		t.Fatalf("expected error to propagate")
	}
	if calls != 1 || dropped != 0 {
		t.Fatalf("expected no retry on remote command failure, got calls=%d dropped=%d", calls, dropped)
	}
}

func TestSSHRunWithRetryDoesNotRetryWhenContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	dropped := 0
	_, err := sshRunWithRetry(
		ctx,
		func(context.Context) ([]byte, error) {
			calls++
			return []byte("mux_client_request_session: read from master failed: Broken pipe"), context.Canceled
		},
		func() bool {
			dropped++
			return true
		},
	)
	if err == nil {
		t.Fatalf("expected error to propagate")
	}
	if calls != 1 || dropped != 0 {
		t.Fatalf("expected no retry after cancellation, got calls=%d dropped=%d", calls, dropped)
	}
}

func TestSSHRunWithRetryDoesNotRetryWhenSocketKept(t *testing.T) {
	calls := 0
	_, err := sshRunWithRetry(
		context.Background(),
		func(context.Context) ([]byte, error) {
			calls++
			return []byte("mux_client_hello_exchange: read packet: Connection reset by peer"), errors.New("exit status 255")
		},
		func() bool { return false },
	)
	if err == nil {
		t.Fatalf("expected error to propagate")
	}
	if calls != 1 {
		t.Fatalf("expected single attempt when socket cannot be removed, got %d", calls)
	}
}

func TestSSHRunWithRetryRetriesAtMostOnce(t *testing.T) {
	calls := 0
	_, err := sshRunWithRetry(
		context.Background(),
		func(context.Context) ([]byte, error) {
			calls++
			return []byte("Control socket connect(/tmp/cm.sock): Connection refused"), errors.New("exit status 255")
		},
		func() bool { return true },
	)
	if err == nil {
		t.Fatalf("expected error after retry exhaustion")
	}
	if calls != 2 {
		t.Fatalf("expected exactly 2 attempts, got %d", calls)
	}
}

func TestIsStaleSSHControlSocketOutput(t *testing.T) {
	cases := []struct {
		output string
		want   bool
	}{
		{"Control socket connect(/Users/a/.cache/aquarun/ssh/cm-abc.sock): Connection refused", true},
		{"mux_client_request_session: read from master failed: Broken pipe", true},
		{"mux_client_hello_exchange: write error: Broken pipe", true},
		{"Master refused session request", true},
		{"Permission denied (publickey).", false},
		{"ssh: connect to host 127.0.0.1 port 22: Connection refused", false},
		{"launchctl bootstrap gui/501: Input/output error", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isStaleSSHControlSocketOutput(tc.output); got != tc.want {
			t.Fatalf("isStaleSSHControlSocketOutput(%q) = %t, want %t", tc.output, got, tc.want)
		}
	}
}

func TestRemoveSSHControlSocketOnlyRemovesSockets(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "aq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	t.Setenv("HOME", home)
	sock := sshControlSocketPath(home, "e2e", "/keys/id_e2e")
	if sock == "" {
		t.Fatalf("expected control socket path")
	}
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}

	if removeSSHControlSocket("e2e", "/keys/id_e2e") {
		t.Fatalf("expected false when socket is absent")
	}

	if err := os.WriteFile(sock, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	if removeSSHControlSocket("e2e", "/keys/id_e2e") {
		t.Fatalf("expected regular file not to be removed")
	}
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("expected regular file to remain: %v", err)
	}
	if err := os.Remove(sock); err != nil {
		t.Fatal(err)
	}

	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if !removeSSHControlSocket("e2e", "/keys/id_e2e") {
		t.Fatalf("expected stale socket to be removed")
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatalf("expected socket to be gone, stat err=%v", err)
	}
}
