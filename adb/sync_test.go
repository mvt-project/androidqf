package adb

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSyncPullToWriterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requested := make(chan struct{})
	address := startFakeADBServer(t, func(conn net.Conn) error {
		if err := expectHostRequest(conn, "host:transport-any"); err != nil {
			return err
		}
		if err := expectHostRequest(conn, "sync:"); err != nil {
			return err
		}
		if err := expectSyncRequest(conn, "RECV", "/policy"); err != nil {
			return err
		}
		close(requested)
		var data [1]byte
		_, err := conn.Read(data[:])
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	})
	client := &ADB{serverAddress: address}
	client.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- client.SyncPullToWriter("/policy", io.Discard) }()
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("sync request did not reach server")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SyncPullToWriter() = %v, want cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sync transfer did not stop after cancellation")
	}
}

func TestSyncPullToWriter(t *testing.T) {
	address := startFakeADBServer(t, func(conn net.Conn) error {
		if err := expectHostRequest(conn, "host:transport:device-1"); err != nil {
			return err
		}
		if err := expectHostRequest(conn, "sync:"); err != nil {
			return err
		}
		if err := expectSyncRequest(conn, "RECV", "/sys/fs/selinux/policy"); err != nil {
			return err
		}
		if err := writeSyncFrame(conn, "DATA", []byte("active ")); err != nil {
			return err
		}
		if err := writeSyncFrame(conn, "DATA", []byte("policy")); err != nil {
			return err
		}
		return writeSyncFrame(conn, "DONE", nil)
	})

	client := &ADB{Serial: "device-1", serverAddress: address}
	var output bytes.Buffer
	if err := client.SyncPullToWriter("/sys/fs/selinux/policy", &output); err != nil {
		t.Fatalf("SyncPullToWriter() error = %v", err)
	}
	if got := output.String(); got != "active policy" {
		t.Fatalf("SyncPullToWriter() output = %q, want %q", got, "active policy")
	}
}

func TestServerAddressFromEnv(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		want    string
		wantErr bool
	}{
		{name: "default", want: "127.0.0.1:5037"},
		{name: "port", env: map[string]string{"ANDROID_ADB_SERVER_PORT": "5038"}, want: "127.0.0.1:5038"},
		{name: "address", env: map[string]string{"ANDROID_ADB_SERVER_ADDRESS": "adb-host"}, want: "adb-host:5037"},
		{name: "IPv6 address", env: map[string]string{"ANDROID_ADB_SERVER_ADDRESS": "::1", "ANDROID_ADB_SERVER_PORT": "5038"}, want: "[::1]:5038"},
		{name: "bracketed IPv6 address", env: map[string]string{"ANDROID_ADB_SERVER_ADDRESS": "[::1]", "ANDROID_ADB_SERVER_PORT": "5038"}, want: "[::1]:5038"},
		{name: "IPv6 socket", env: map[string]string{"ADB_SERVER_SOCKET": "tcp:[::1]:5038"}, want: "[::1]:5038"},
		{name: "socket with host", env: map[string]string{"ADB_SERVER_SOCKET": "tcp:adb-host:5039"}, want: "adb-host:5039"},
		{name: "socket with port only", env: map[string]string{"ADB_SERVER_SOCKET": "tcp:5039"}, want: "127.0.0.1:5039"},
		{name: "socket wins", env: map[string]string{"ADB_SERVER_SOCKET": "tcp:5039", "ANDROID_ADB_SERVER_PORT": "5038"}, want: "127.0.0.1:5039"},
		{name: "invalid port", env: map[string]string{"ANDROID_ADB_SERVER_PORT": "65536"}, wantErr: true},
		{name: "non-numeric port", env: map[string]string{"ANDROID_ADB_SERVER_PORT": "adb"}, wantErr: true},
		{name: "unsupported socket", env: map[string]string{"ADB_SERVER_SOCKET": "localfilesystem:/tmp/adb"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := serverAddressFromEnv(func(key string) string { return test.env[key] })
			if test.wantErr {
				if err == nil {
					t.Fatalf("serverAddressFromEnv() = %q, want error", got)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("serverAddressFromEnv() = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestDialADBServerLocalhost(t *testing.T) {
	v4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer v4.Close()
	_, port, err := net.SplitHostPort(v4.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	v6, err := net.Listen("tcp6", net.JoinHostPort("::1", port))
	if err != nil {
		t.Skipf("cannot listen on both loopback addresses: %v", err)
	}
	defer v6.Close()

	address := net.JoinHostPort("localhost", port)
	conn, err := dialADBServer(t.Context(), address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got, want := conn.RemoteAddr().String(), v4.Addr().String(); got != want {
		t.Fatalf("with both listeners, connected to %s, want %s", got, want)
	}

	if err := v4.Close(); err != nil {
		t.Fatal(err)
	}
	fallback, err := dialADBServer(t.Context(), address)
	if err != nil {
		if runtime.GOOS == "windows" {
			return
		}
		t.Fatal(err)
	}
	defer fallback.Close()
	if runtime.GOOS == "windows" {
		t.Fatal("unexpected localhost fallback on Windows")
	}
	if got, want := fallback.RemoteAddr().String(), v6.Addr().String(); got != want {
		t.Fatalf("with only IPv6 listening, connected to %s, want %s", got, want)
	}
}

func TestSyncPullToWriterUsesADBServerPortFromEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script as the adb executable")
	}
	address := startFakeADBServer(t, func(conn net.Conn) error {
		if err := expectHostRequest(conn, "host:transport:device-1"); err != nil {
			return err
		}
		if err := expectHostRequest(conn, "sync:"); err != nil {
			return err
		}
		if err := expectSyncRequest(conn, "RECV", "/sys/fs/selinux/policy"); err != nil {
			return err
		}
		if err := writeSyncFrame(conn, "DATA", []byte("policy")); err != nil {
			return err
		}
		return writeSyncFrame(conn, "DONE", nil)
	})
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	script := "#!/bin/sh\nprintf 'List of devices attached\\ndevice-1\\tdevice\\n'\n"
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ADB_SERVER_SOCKET", "")
	t.Setenv("ANDROID_ADB_SERVER_ADDRESS", "")
	t.Setenv("ANDROID_ADB_SERVER_PORT", port)

	client, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	client.Serial = "device-1"
	var output bytes.Buffer
	if err := client.SyncPullToWriter("/sys/fs/selinux/policy", &output); err != nil {
		t.Fatalf("SyncPullToWriter() error = %v", err)
	}
	if got := output.String(); got != "policy" {
		t.Fatalf("SyncPullToWriter() output = %q, want %q", got, "policy")
	}
}

func TestSyncPullToWriterUsesAnyTransportWithoutSerial(t *testing.T) {
	address := startFakeADBServer(t, func(conn net.Conn) error {
		if err := expectHostRequest(conn, "host:transport-any"); err != nil {
			return err
		}
		if err := expectHostRequest(conn, "sync:"); err != nil {
			return err
		}
		if err := expectSyncRequest(conn, "RECV", "/vendor/policy"); err != nil {
			return err
		}
		return writeSyncFrame(conn, "DONE", nil)
	})

	client := &ADB{serverAddress: address}
	if err := client.SyncPullToWriter("/vendor/policy", io.Discard); err != nil {
		t.Fatalf("SyncPullToWriter() error = %v", err)
	}
}

func TestSyncPullToWriterReportsHostFailure(t *testing.T) {
	address := startFakeADBServer(t, func(conn net.Conn) error {
		request, err := readHostRequest(conn)
		if err != nil {
			return err
		}
		if request != "host:transport:missing" {
			return fmt.Errorf("host request = %q", request)
		}
		if _, err := io.WriteString(conn, "FAIL0010device not found"); err != nil {
			return err
		}
		return nil
	})

	client := &ADB{Serial: "missing", serverAddress: address}
	err := client.SyncPullToWriter("/policy", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "device not found") {
		t.Fatalf("SyncPullToWriter() error = %v, want device-not-found failure", err)
	}
}

func TestSyncPullToWriterReportsSyncFailure(t *testing.T) {
	address := startFakeADBServer(t, func(conn net.Conn) error {
		if err := expectHostRequest(conn, "host:transport-any"); err != nil {
			return err
		}
		if err := expectHostRequest(conn, "sync:"); err != nil {
			return err
		}
		if err := expectSyncRequest(conn, "RECV", "/missing"); err != nil {
			return err
		}
		return writeSyncFrame(conn, "FAIL", []byte("No such file"))
	})

	client := &ADB{serverAddress: address}
	err := client.SyncPullToWriter("/missing", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "No such file") {
		t.Fatalf("SyncPullToWriter() error = %v, want missing-file failure", err)
	}
}

func TestReceiveSyncFileRejectsInvalidResponses(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{
			name: "unknown response",
			data: syncFrame("NOPE", nil),
		},
		{
			name: "oversized data",
			data: syncHeader("DATA", maxSyncFrameSize+1),
		},
		{
			name: "oversized failure",
			data: syncHeader("FAIL", maxSyncFrameSize+1),
		},
		{
			name: "truncated data",
			data: append(syncHeader("DATA", 8), []byte("short")...),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := receiveSyncFile(bytes.NewReader(tt.data), io.Discard); err == nil {
				t.Fatal("receiveSyncFile() error = nil, want error")
			}
		})
	}
}

func TestReceiveSyncFilePropagatesWriterFailure(t *testing.T) {
	input := append(syncFrame("DATA", []byte("policy")), syncFrame("DONE", nil)...)
	wantErr := errors.New("write failed")
	writer := errorWriter{err: wantErr}

	err := receiveSyncFile(bytes.NewReader(input), writer)
	if !errors.Is(err, wantErr) {
		t.Fatalf("receiveSyncFile() error = %v, want %v", err, wantErr)
	}
}

type errorWriter struct {
	err error
}

func (w errorWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func startFakeADBServer(t *testing.T, serve func(net.Conn) error) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	t.Cleanup(func() {
		_ = listener.Close()
	})

	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		done <- serve(conn)
	}()
	t.Cleanup(func() {
		// Unblock Accept when the client never connected.
		_ = listener.Close()
		if err := <-done; err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("fake ADB server error: %v", err)
		}
	})

	return listener.Addr().String()
}

func expectHostRequest(conn net.Conn, want string) error {
	got, err := readHostRequest(conn)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("host request = %q, want %q", got, want)
	}
	_, err = io.WriteString(conn, "OKAY")
	return err
}

func readHostRequest(reader io.Reader) (string, error) {
	lengthBytes := make([]byte, 4)
	if _, err := io.ReadFull(reader, lengthBytes); err != nil {
		return "", err
	}
	length, err := strconv.ParseUint(string(lengthBytes), 16, 16)
	if err != nil {
		return "", err
	}
	request := make([]byte, int(length))
	if _, err := io.ReadFull(reader, request); err != nil {
		return "", err
	}
	return string(request), nil
}

func expectSyncRequest(reader io.Reader, wantID, wantPath string) error {
	header := make([]byte, 8)
	if _, err := io.ReadFull(reader, header); err != nil {
		return err
	}
	if got := string(header[:4]); got != wantID {
		return fmt.Errorf("sync request ID = %q, want %q", got, wantID)
	}
	length := binary.LittleEndian.Uint32(header[4:])
	path := make([]byte, int(length))
	if _, err := io.ReadFull(reader, path); err != nil {
		return err
	}
	if got := string(path); got != wantPath {
		return fmt.Errorf("sync request path = %q, want %q", got, wantPath)
	}
	return nil
}

func writeSyncFrame(writer io.Writer, id string, data []byte) error {
	if err := writeBytes(writer, syncHeader(id, len(data))); err != nil {
		return err
	}
	return writeBytes(writer, data)
}

func syncFrame(id string, data []byte) []byte {
	return append(syncHeader(id, len(data)), data...)
}

func syncHeader(id string, length int) []byte {
	header := make([]byte, 8)
	copy(header[:4], id)
	binary.LittleEndian.PutUint32(header[4:], uint32(length))
	return header
}
