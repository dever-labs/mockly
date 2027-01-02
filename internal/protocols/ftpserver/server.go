package ftpserver

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/connguard"
	"github.com/dever-labs/mockly/internal/scenarios"
)

type Server struct {
	cfg       *config.FTPConfig
	scenarios *scenarios.Store
	log       *logger.Logger

	mu       sync.RWMutex
	files    []config.FTPFile
	listener net.Listener

	ready     chan struct{}
	readyOnce sync.Once
}

func New(cfg *config.FTPConfig, sc *scenarios.Store, log *logger.Logger) *Server {
	return &Server{cfg: cfg, scenarios: sc, log: log, files: normalizeFTPFiles(cfg.Files), ready: make(chan struct{})}
}

// Ready returns a channel that's closed once the TCP listener is bound and
// accepting connections. Useful for tests (and any other caller) that need
// to wait for actual readiness instead of polling/sleeping.
func (s *Server) Ready() <-chan struct{} {
	return s.ready
}

func (s *Server) SetFiles(files []config.FTPFile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files = normalizeFTPFiles(files)
}

func (s *Server) GetFiles() []config.FTPFile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]config.FTPFile(nil), s.files...)
}

func normalizeFTPFiles(files []config.FTPFile) []config.FTPFile {
	out := append([]config.FTPFile(nil), files...)
	for i := range out {
		if out[i].Size == 0 {
			out[i].Size = int64(len(out[i].Content))
		}
		if out[i].Permissions == "" {
			out[i].Permissions = "-rw-r--r--"
		}
		if !strings.HasPrefix(out[i].Path, "/") {
			out[i].Path = "/" + out[i].Path
		}
	}
	return out
}

func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", s.cfg.Port))
	if err != nil {
		return fmt.Errorf("ftp server listen :%d: %w", s.cfg.Port, err)
	}
	s.listener = ln
	s.readyOnce.Do(func() { close(s.ready) })
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				return err
			}
		}
		go s.handleConn(conn)
	}
}

// listenPassive opens a data-connection listener for PASV mode. When
// PassivePortStart is configured (the default is 50000), it binds to the
// first free port in a 1000-port range starting there, so operators can open
// a fixed, predictable range through a firewall/NAT instead of allowing
// every ephemeral port. It falls back to an OS-assigned port if the whole
// range is exhausted or PassivePortStart is unset/zero.
func (s *Server) listenPassive() (net.Listener, error) {
	start := s.cfg.PassivePortStart
	if start <= 0 {
		return net.Listen("tcp", "127.0.0.1:0")
	}
	const rangeSize = 1000
	for port := start; port < start+rangeSize; port++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			return ln, nil
		}
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

func (s *Server) handleConn(conn net.Conn) {
	defer conn.Close() //nolint:errcheck
	defer connguard.Recover(s.log, "ftp")
	reader := bufio.NewReader(conn)
	cwd := "/"
	var passive net.Listener
	var pendingUser, authedUser string
	authenticated := len(s.cfg.Users) == 0
	defer func() {
		if passive != nil {
			_ = passive.Close()
		}
	}()
	_, _ = conn.Write([]byte("220 Mockly FTP Server ready\r\n"))
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		parts := strings.Fields(line)
		if len(parts) == 0 {
			continue
		}
		cmd := strings.ToUpper(parts[0])
		arg := ""
		if len(parts) > 1 {
			arg = strings.Join(parts[1:], " ")
		}
		if requiresAuth(cmd) && !authenticated {
			_, _ = conn.Write([]byte("530 Please login with USER and PASS\r\n"))
			continue
		}
		switch cmd {
		case "USER":
			pendingUser = arg
			_, _ = conn.Write([]byte("331 Password required\r\n"))
		case "PASS":
			if len(s.cfg.Users) == 0 {
				authedUser = pendingUser
				authenticated = true
				_, _ = conn.Write([]byte("230 User logged in\r\n"))
				continue
			}
			if u, ok := s.findUser(pendingUser, arg); ok {
				authedUser = u.Username
				authenticated = true
				_, _ = conn.Write([]byte("230 User logged in\r\n"))
			} else {
				authenticated = false
				_, _ = conn.Write([]byte("530 Login incorrect\r\n"))
			}
		case "SYST":
			_, _ = conn.Write([]byte("215 UNIX Type: L8\r\n"))
		case "FEAT":
			_, _ = conn.Write([]byte("211 Features:\r\n PASV\r\n211 End\r\n"))
		case "PWD":
			_, _ = fmt.Fprintf(conn, "257 %q is current directory\r\n", cwd)
		case "CWD":
			cwd = ftpAbsPath(cwd, arg)
			_, _ = conn.Write([]byte("250 Directory changed\r\n"))
		case "TYPE":
			_, _ = conn.Write([]byte("200 Type set\r\n"))
		case "PASV":
			if passive != nil {
				_ = passive.Close()
			}
			passive, err = s.listenPassive()
			if err != nil {
				_, _ = conn.Write([]byte("425 Can't open data connection\r\n"))
				continue
			}
			port := passive.Addr().(*net.TCPAddr).Port
			p1, p2 := port/256, port%256
			_, _ = fmt.Fprintf(conn, "227 Entering Passive Mode (127,0,0,1,%d,%d)\r\n", p1, p2)
		case "LIST", "NLST":
			if s.maybeInjectFault(conn) {
				return
			}
			if passive == nil {
				_, _ = conn.Write([]byte("425 Use PASV first\r\n"))
				continue
			}
			_, _ = conn.Write([]byte("125 Data connection open\r\n"))
			dataConn, err := acceptData(passive)
			_ = passive.Close()
			passive = nil
			if err != nil {
				_, _ = conn.Write([]byte("425 Can't open data connection\r\n"))
				continue
			}
			err = writeData(dataConn, s.listing(ftpAbsPath(cwd, arg), cmd == "NLST", s.allowedFiles(authedUser)))
			_ = dataConn.Close()
			replyTransfer(conn, err)
		case "RETR":
			if s.maybeInjectFault(conn) {
				return
			}
			if passive == nil {
				_, _ = conn.Write([]byte("425 Use PASV first\r\n"))
				continue
			}
			file, ok := s.findFile(ftpAbsPath(cwd, arg), s.allowedFiles(authedUser))
			if !ok {
				_, _ = conn.Write([]byte("550 No such file\r\n"))
				continue
			}
			_, _ = conn.Write([]byte("150 Opening data connection\r\n"))
			dataConn, err := acceptData(passive)
			_ = passive.Close()
			passive = nil
			if err != nil {
				_, _ = conn.Write([]byte("425 Can't open data connection\r\n"))
				continue
			}
			err = writeData(dataConn, file.Content)
			_ = dataConn.Close()
			replyTransfer(conn, err)
		case "STOR":
			if s.maybeInjectFault(conn) {
				return
			}
			if passive == nil {
				_, _ = conn.Write([]byte("425 Use PASV first\r\n"))
				continue
			}
			// A user restricted by allowed_files may only upload over one
			// of its allowed files; anyone else may upload to any path.
			if allowed := s.allowedFiles(authedUser); allowed != nil {
				if _, ok := s.findFile(ftpAbsPath(cwd, arg), allowed); !ok {
					_, _ = conn.Write([]byte("550 Permission denied\r\n"))
					continue
				}
			}
			_, _ = conn.Write([]byte("150 Opening data connection\r\n"))
			dataConn, err := acceptData(passive)
			_ = passive.Close()
			passive = nil
			if err != nil {
				_, _ = conn.Write([]byte("425 Can't open data connection\r\n"))
				continue
			}
			// Uploads are accepted and discarded: they never become files
			// that LIST or RETR can see. The discard is capped so a client
			// can't stream without end into the server.
			n, err := io.Copy(io.Discard, io.LimitReader(idleReader{dataConn}, maxUploadBytes+1))
			_ = dataConn.Close()
			switch {
			case n > maxUploadBytes:
				_, _ = fmt.Fprintf(conn, "552 Upload exceeds the %d-byte limit\r\n", maxUploadBytes)
			case err != nil:
				_, _ = conn.Write([]byte("426 Connection closed; transfer aborted\r\n"))
			default:
				_, _ = conn.Write([]byte("226 Transfer complete\r\n"))
			}
		case "DELE":
			if _, ok := s.findFile(ftpAbsPath(cwd, arg), s.allowedFiles(authedUser)); !ok {
				_, _ = conn.Write([]byte("550 No such file\r\n"))
				continue
			}
			s.deleteFile(ftpAbsPath(cwd, arg))
			_, _ = conn.Write([]byte("250 Deleted\r\n"))
		case "SIZE":
			file, ok := s.findFile(ftpAbsPath(cwd, arg), s.allowedFiles(authedUser))
			if !ok {
				_, _ = conn.Write([]byte("550 Not found\r\n"))
				continue
			}
			_, _ = fmt.Fprintf(conn, "213 %d\r\n", file.Size)
		case "QUIT":
			_, _ = conn.Write([]byte("221 Goodbye\r\n"))
			return
		default:
			_, _ = conn.Write([]byte("502 Command not implemented\r\n"))
		}
	}
}

// maxUploadBytes caps how much of a STOR upload is read (and discarded)
// before the transfer is aborted with 552. A var so tests can lower it.
var maxUploadBytes int64 = 64 << 20

// dataIdleTimeout bounds how long a passive data connection may take to be
// opened by the client, and how long a transfer on it may stall, so a
// client that never connects (or stops sending) can't block its control
// connection forever. A var so tests can lower it.
var dataIdleTimeout = 30 * time.Second

// acceptData accepts the client's passive data connection, giving up after
// dataIdleTimeout.
func acceptData(ln net.Listener) (net.Conn, error) {
	if tl, ok := ln.(*net.TCPListener); ok {
		_ = tl.SetDeadline(time.Now().Add(dataIdleTimeout))
	}
	return ln.Accept()
}

// writeData sends content on a data connection in chunks, failing when
// one chunk stalls for longer than dataIdleTimeout — an idle timeout, so a
// slow but moving download of a large file is not cut off.
func writeData(conn net.Conn, content string) error {
	const chunk = 32 * 1024
	for len(content) > 0 {
		n := min(chunk, len(content))
		_ = conn.SetWriteDeadline(time.Now().Add(dataIdleTimeout))
		if _, err := io.WriteString(conn, content[:n]); err != nil {
			return err
		}
		content = content[n:]
	}
	return nil
}

// replyTransfer answers the end of a download on the control connection.
func replyTransfer(conn net.Conn, err error) {
	if err != nil {
		_, _ = conn.Write([]byte("426 Connection closed; transfer aborted\r\n"))
		return
	}
	_, _ = conn.Write([]byte("226 Transfer complete\r\n"))
}

// idleReader reads from a data connection, failing a read that stalls for
// longer than dataIdleTimeout.
type idleReader struct{ conn net.Conn }

func (r idleReader) Read(p []byte) (int, error) {
	_ = r.conn.SetReadDeadline(time.Now().Add(dataIdleTimeout))
	return r.conn.Read(p)
}

func (s *Server) maybeInjectFault(conn net.Conn) bool {
	fault := s.scenarios.EffectiveFTPFault()
	if fault == nil {
		return false
	}
	if fault.Delay.Duration > 0 {
		time.Sleep(fault.Delay.Duration)
	}
	if s.scenarios.RollFault(fault.ErrorRate) {
		code := fault.Code
		if code == 0 {
			code = 421
		}
		msg := fault.Message
		if msg == "" {
			msg = "Service not available"
		}
		_, _ = fmt.Fprintf(conn, "%d %s\r\n", code, msg)
		return true
	}
	return false
}

func ftpAbsPath(cwd, p string) string {
	if p == "" {
		return cwd
	}
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	return path.Clean(path.Join(cwd, p))
}

func requiresAuth(cmd string) bool {
	switch cmd {
	case "LIST", "NLST", "RETR", "STOR", "DELE", "SIZE":
		return true
	default:
		return false
	}
}

func (s *Server) findUser(username, password string) (config.FTPUser, bool) {
	for _, u := range s.cfg.Users {
		if u.Username == username && u.Password == password {
			return u, true
		}
	}
	return config.FTPUser{}, false
}

// allowedFiles returns the set of file IDs username is restricted to, or nil
// when unrestricted (no Users configured, unknown user, or an empty
// AllowedFiles list on that user's record).
func (s *Server) allowedFiles(username string) map[string]bool {
	if len(s.cfg.Users) == 0 {
		return nil
	}
	for _, u := range s.cfg.Users {
		if u.Username == username {
			if len(u.AllowedFiles) == 0 {
				return nil
			}
			allowed := make(map[string]bool, len(u.AllowedFiles))
			for _, id := range u.AllowedFiles {
				allowed[id] = true
			}
			return allowed
		}
	}
	return nil
}

func (s *Server) listing(target string, namesOnly bool, allowed map[string]bool) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if target == "" {
		target = "/"
	}
	dir := target
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	var b strings.Builder
	for _, file := range s.files {
		if allowed != nil && !allowed[file.ID] {
			continue
		}
		fileDir := path.Dir(file.Path)
		if !strings.HasSuffix(fileDir, "/") {
			fileDir += "/"
		}
		if fileDir != dir {
			continue
		}
		name := path.Base(file.Path)
		if namesOnly {
			fmt.Fprintf(&b, "%s\r\n", name)
		} else {
			fmt.Fprintf(&b, "%s 1 ftp ftp %d Jan 01 00:00 %s\r\n", file.Permissions, file.Size, name)
		}
	}
	return b.String()
}

func (s *Server) findFile(filePath string, allowed map[string]bool) (config.FTPFile, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, file := range s.files {
		if file.Path == filePath {
			if allowed != nil && !allowed[file.ID] {
				return config.FTPFile{}, false
			}
			return file, true
		}
	}
	return config.FTPFile{}, false
}

func (s *Server) deleteFile(filePath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	filtered := s.files[:0]
	for _, file := range s.files {
		if file.Path != filePath {
			filtered = append(filtered, file)
		}
	}
	s.files = append([]config.FTPFile(nil), filtered...)
}

func (s *Server) StatusInfo() map[string]interface{} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return map[string]interface{}{"protocol": "ftp", "enabled": s.cfg.Enabled, "port": s.cfg.Port, "files": len(s.files)}
}
