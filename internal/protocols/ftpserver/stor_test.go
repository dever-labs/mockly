package ftpserver

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/scenarios"
)

// startFTPServerWithConfig boots a server for cfg on a free port (cfg.Port
// is overwritten) and returns its control address.
func startFTPServerWithConfig(t *testing.T, cfg *config.FTPConfig) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	cfg.Port = ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	cfg.Enabled = true
	srv := New(cfg, scenarios.New(nil), logger.New(100))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(ctx) }()
	select {
	case <-srv.Ready():
	case err := <-errCh:
		t.Fatalf("ftp server exited before it was ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("ftp server never became ready")
	}
	return fmt.Sprintf("127.0.0.1:%d", cfg.Port)
}

func ftpLogin(t *testing.T, conn net.Conn, r *bufio.Reader, user, pass string) {
	t.Helper()
	_ = ftpCmd(t, conn, r, "USER "+user)
	if resp := ftpCmd(t, conn, r, "PASS "+pass); !strings.HasPrefix(resp, "230") {
		t.Fatalf("PASS = %q, want 230", resp)
	}
}

// ftpReadReply reads one control-connection reply line.
func ftpReadReply(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read FTP reply: %v", err)
	}
	return strings.TrimRight(line, "\r\n")
}

// ftpStor uploads data to target over a fresh PASV connection and returns
// the preliminary (150) and final replies.
func ftpStor(t *testing.T, conn net.Conn, r *bufio.Reader, target string, data []byte) (string, string) {
	t.Helper()
	dataConn, err := net.DialTimeout("tcp", parsePASVAddr(t, ftpCmd(t, conn, r, "PASV")), time.Second)
	if err != nil {
		t.Fatalf("dial PASV: %v", err)
	}
	defer dataConn.Close() //nolint:errcheck
	first := ftpCmd(t, conn, r, "STOR "+target)
	if !strings.HasPrefix(first, "150") {
		return first, ""
	}
	_, _ = dataConn.Write(data)
	_ = dataConn.Close()
	return first, ftpReadReply(t, r)
}

// ftpNLST returns the NLST data for dir.
func ftpNLST(t *testing.T, conn net.Conn, r *bufio.Reader, dir string) string {
	t.Helper()
	dataConn, err := net.DialTimeout("tcp", parsePASVAddr(t, ftpCmd(t, conn, r, "PASV")), time.Second)
	if err != nil {
		t.Fatalf("dial PASV: %v", err)
	}
	defer dataConn.Close() //nolint:errcheck
	_ = dataConn.SetDeadline(time.Now().Add(2 * time.Second))
	if resp := ftpCmd(t, conn, r, "NLST "+dir); !strings.HasPrefix(resp, "125") {
		t.Fatalf("NLST = %q, want 125", resp)
	}
	body, _ := io.ReadAll(dataConn)
	if resp := ftpReadReply(t, r); !strings.HasPrefix(resp, "226") {
		t.Fatalf("NLST final reply = %q, want 226", resp)
	}
	return string(body)
}

func TestFTPServer_STOR_AcceptsAndDiscardsUpload(t *testing.T) {
	addr := startFTPServerWithConfig(t, &config.FTPConfig{
		Files: []config.FTPFile{{ID: "a", Path: "/up/existing.txt", Content: "x"}},
	})
	conn, r := ftpConn(t, addr)
	ftpLogin(t, conn, r, "anyone", "x")

	first, final := ftpStor(t, conn, r, "/up/new.txt", []byte("uploaded content"))
	if !strings.HasPrefix(first, "150") || !strings.HasPrefix(final, "226") {
		t.Fatalf("STOR replies = %q, %q; want 150 then 226", first, final)
	}
	// The upload is discarded: it does not appear in a listing.
	if got := ftpNLST(t, conn, r, "/up"); got != "existing.txt\r\n" {
		t.Fatalf("NLST after STOR = %q, want only existing.txt", got)
	}
}

func TestFTPServer_STOR_OverLimitAborted(t *testing.T) {
	old := maxUploadBytes
	maxUploadBytes = 8
	t.Cleanup(func() { maxUploadBytes = old })

	addr := startFTPServerWithConfig(t, &config.FTPConfig{})
	conn, r := ftpConn(t, addr)
	ftpLogin(t, conn, r, "anyone", "x")

	_, final := ftpStor(t, conn, r, "/big.bin", []byte(strings.Repeat("z", 100)))
	if !strings.HasPrefix(final, "552") {
		t.Fatalf("STOR over limit final reply = %q, want 552", final)
	}
	// Exactly at the limit is fine, and the control connection still works.
	_, final = ftpStor(t, conn, r, "/ok.bin", []byte("12345678"))
	if !strings.HasPrefix(final, "226") {
		t.Fatalf("STOR at limit final reply = %q, want 226", final)
	}
}

func TestFTPServer_STOR_DataConnectionNeverOpened(t *testing.T) {
	old := dataIdleTimeout
	dataIdleTimeout = 100 * time.Millisecond
	t.Cleanup(func() { dataIdleTimeout = old })

	addr := startFTPServerWithConfig(t, &config.FTPConfig{})
	conn, r := ftpConn(t, addr)
	ftpLogin(t, conn, r, "anyone", "x")

	if resp := ftpCmd(t, conn, r, "PASV"); !strings.HasPrefix(resp, "227") {
		t.Fatalf("PASV = %q", resp)
	}
	if resp := ftpCmd(t, conn, r, "STOR /never.txt"); !strings.HasPrefix(resp, "150") {
		t.Fatalf("STOR = %q, want 150", resp)
	}
	if resp := ftpReadReply(t, r); !strings.HasPrefix(resp, "425") {
		t.Fatalf("STOR without a data connection = %q, want 425", resp)
	}
	if resp := ftpCmd(t, conn, r, "PWD"); !strings.HasPrefix(resp, "257") {
		t.Fatalf("control connection unusable after timeout: PWD = %q", resp)
	}
}

func TestFTPServer_STOR_RestrictedByAllowedFiles(t *testing.T) {
	addr := startFTPServerWithConfig(t, &config.FTPConfig{
		Users: []config.FTPUser{{Username: "alice", Password: "pw", AllowedFiles: []string{"f-alice"}}},
		Files: []config.FTPFile{
			{ID: "f-alice", Path: "/alice.txt", Content: "a"},
			{ID: "f-bob", Path: "/bob.txt", Content: "b"},
		},
	})
	conn, r := ftpConn(t, addr)
	ftpLogin(t, conn, r, "alice", "pw")

	for _, target := range []string{"/bob.txt", "/new.txt"} {
		if first, _ := ftpStor(t, conn, r, target, []byte("data")); !strings.HasPrefix(first, "550") {
			t.Fatalf("STOR %s by restricted user = %q, want 550", target, first)
		}
	}
	first, final := ftpStor(t, conn, r, "/alice.txt", []byte("data"))
	if !strings.HasPrefix(first, "150") || !strings.HasPrefix(final, "226") {
		t.Fatalf("STOR /alice.txt replies = %q, %q; want 150 then 226", first, final)
	}
}

func TestFTPServer_NLST_NamesOnlyAndFiltered(t *testing.T) {
	files := []config.FTPFile{
		{ID: "r1", Path: "/reports/daily.csv", Content: "1"},
		{ID: "r2", Path: "/reports/weekly.csv", Content: "22"},
		{ID: "other", Path: "/data/config.json", Content: "{}"},
	}
	addr := startFTPServerWithConfig(t, &config.FTPConfig{Files: files})
	conn, r := ftpConn(t, addr)
	ftpLogin(t, conn, r, "anyone", "x")
	if got := ftpNLST(t, conn, r, "/reports"); got != "daily.csv\r\nweekly.csv\r\n" {
		t.Fatalf("NLST /reports = %q, want bare names", got)
	}

	addr = startFTPServerWithConfig(t, &config.FTPConfig{
		Users: []config.FTPUser{{Username: "alice", Password: "pw", AllowedFiles: []string{"r2"}}},
		Files: files,
	})
	conn, r = ftpConn(t, addr)
	ftpLogin(t, conn, r, "alice", "pw")
	if got := ftpNLST(t, conn, r, "/reports"); got != "weekly.csv\r\n" {
		t.Fatalf("NLST /reports for restricted user = %q, want only weekly.csv", got)
	}
}

// TestFTPServer_RETR_IdleTimeout checks a download is cut off (426) only
// when the client stops reading for dataIdleTimeout, while a slow download
// that keeps moving for longer than that completes.
func TestFTPServer_RETR_IdleTimeout(t *testing.T) {
	old := dataIdleTimeout
	dataIdleTimeout = 300 * time.Millisecond
	t.Cleanup(func() { dataIdleTimeout = old })

	content := strings.Repeat("0123456789abcdef", 1<<19) // 8 MiB: more than the socket buffers
	addr := startFTPServerWithConfig(t, &config.FTPConfig{Files: []config.FTPFile{{ID: "big", Path: "/big.bin", Content: content}}})
	conn, r := ftpConn(t, addr)
	ftpLogin(t, conn, r, "anyone", "x")
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))

	retr := func() net.Conn {
		dataConn, err := net.DialTimeout("tcp", parsePASVAddr(t, ftpCmd(t, conn, r, "PASV")), time.Second)
		if err != nil {
			t.Fatalf("dial PASV: %v", err)
		}
		if resp := ftpCmd(t, conn, r, "RETR /big.bin"); !strings.HasPrefix(resp, "150") {
			t.Fatalf("RETR = %q, want 150", resp)
		}
		return dataConn
	}

	// Slow but moving: 1 MiB every 100ms, about 0.8s in all (over the
	// 300ms timeout), never idle for long.
	dataConn := retr()
	got := 0
	buf := make([]byte, 1<<20)
	for {
		n, err := io.ReadFull(dataConn, buf)
		got += n
		if err != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = dataConn.Close()
	if final := ftpReadReply(t, r); !strings.HasPrefix(final, "226") || got != len(content) {
		t.Fatalf("slow download: %q after %d of %d bytes, want 226 and all of it", final, got, len(content))
	}

	// Stalled: the client never reads.
	dataConn = retr()
	defer dataConn.Close() //nolint:errcheck
	if final := ftpReadReply(t, r); !strings.HasPrefix(final, "426") {
		t.Fatalf("stalled download final reply = %q, want 426", final)
	}
}
