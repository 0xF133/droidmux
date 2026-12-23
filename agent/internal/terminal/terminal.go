// Package terminal manages interactive shell sessions for the agent. Sessions
// run independently of the task queue and are bound to one C2 WebSocket
// session.
package terminal

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

const (
	readBufferBytes    = 16 * 1024
	defaultShell       = "/system/bin/sh"
	defaultMaxSessions = 1
	killGrace          = 500 * time.Millisecond
)

// Callbacks receives session output and natural exit notifications. OnData is
// called synchronously from the session read goroutine; it will not be called
// after OnClose.
type Callbacks struct {
	OnData  func(sessionID string, data []byte)
	OnClose func(sessionID, reason string, exitCode int32)
}

// Config configures a Manager.
type Config struct {
	Shell       string
	MaxSessions int
	Logger      *slog.Logger
}

// Manager owns at most MaxSessions concurrent shell sessions.
type Manager struct {
	cb      Callbacks
	shell   string
	max     int
	log     *slog.Logger
	mu      sync.Mutex
	session map[string]*session
	pending int
}

func NewManager(cb Callbacks, cfg Config) *Manager {
	shell := cfg.Shell
	if shell == "" {
		shell = defaultShellPath()
	}
	maxSessions := cfg.MaxSessions
	if maxSessions <= 0 {
		maxSessions = defaultMaxSessions
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{cb: cb, shell: shell, max: maxSessions, log: logger, session: make(map[string]*session)}
}

func defaultShellPath() string {
	if _, err := os.Stat(defaultShell); err == nil {
		return defaultShell
	}
	if _, err := os.Stat("/bin/sh"); err == nil {
		return "/bin/sh"
	}
	return "sh"
}

// Open starts a new shell session.
func (m *Manager) Open(sessionID, kind string, cols, rows int) error {
	if sessionID == "" {
		return errors.New("session_id required")
	}
	if kind != "shell" {
		return fmt.Errorf("unsupported session kind %q", kind)
	}
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 40
	}
	if cols > 1000 {
		cols = 1000
	}
	if rows > 1000 {
		rows = 1000
	}
	m.mu.Lock()
	if _, exists := m.session[sessionID]; exists {
		m.mu.Unlock()
		return errors.New("session already exists")
	}
	if len(m.session)+m.pending >= m.max {
		m.mu.Unlock()
		return errors.New("session limit reached")
	}
	// Reserve a slot while spawning so concurrent opens respect the limit.
	m.pending++
	m.mu.Unlock()

	proc, err := startProcess(m.shell, cols, rows)
	m.mu.Lock()
	m.pending--
	if err == nil {
		if _, exists := m.session[sessionID]; exists {
			err = errors.New("session already exists")
		}
	}
	if err != nil {
		m.mu.Unlock()
		if proc != nil {
			_ = syscall.Kill(-proc.cmd.Process.Pid, syscall.SIGKILL)
			proc.closeFDs()
		}
		return err
	}
	s := &session{
		id: sessionID, manager: m, proc: proc,
		inputCh: make(chan []byte, 64), stop: make(chan struct{}), done: make(chan struct{}),
	}
	m.session[sessionID] = s
	m.mu.Unlock()
	go s.readLoop()
	go s.writeLoop()
	go s.waitLoop()
	return nil
}

// Input queues terminal input for a session. It returns false when the
// session does not exist or its input queue is full.
func (m *Manager) Input(sessionID string, data []byte) bool {
	if len(data) == 0 {
		return true
	}
	s := m.get(sessionID)
	if s == nil || s.proc == nil {
		return false
	}
	cp := append([]byte(nil), data...)
	select {
	case <-s.stop:
		return false
	case s.inputCh <- cp:
		return true
	default:
		return false
	}
}

// Close terminates a session without invoking OnClose.
func (m *Manager) Close(sessionID, reason string) {
	s := m.take(sessionID)
	if s != nil {
		s.terminate()
	}
}

// CloseAll terminates every session, typically when the C2 connection closes.
func (m *Manager) CloseAll(reason string) {
	m.mu.Lock()
	all := m.session
	m.session = make(map[string]*session)
	m.mu.Unlock()
	for _, s := range all {
		s.terminate()
	}
}

func (m *Manager) get(sessionID string) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.session[sessionID]
}

func (m *Manager) take(sessionID string) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.session[sessionID]
	if s != nil {
		delete(m.session, sessionID)
	}
	return s
}

// finish removes s if it is still the active session and reports natural exit.
func (m *Manager) finish(s *session, exitCode int32) {
	m.mu.Lock()
	active := m.session[s.id] == s
	if active {
		delete(m.session, s.id)
	}
	m.mu.Unlock()
	if active && m.cb.OnClose != nil {
		m.cb.OnClose(s.id, "exit", exitCode)
	}
}

type process struct {
	cmd *exec.Cmd
	r   io.ReadCloser
	w   io.WriteCloser
}

func (p *process) closeFDs() {
	if p.w != nil {
		_ = p.w.Close()
	}
	if p.r != nil {
		_ = p.r.Close()
	}
}

type session struct {
	id      string
	manager *Manager
	proc    *process
	inputCh chan []byte
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
}

func (s *session) readLoop() {
	buf := make([]byte, readBufferBytes)
	for {
		n, err := s.proc.r.Read(buf)
		if n > 0 && s.manager.cb.OnData != nil {
			s.manager.cb.OnData(s.id, buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (s *session) writeLoop() {
	for {
		select {
		case <-s.stop:
			return
		case data := <-s.inputCh:
			written := 0
			for written < len(data) {
				n, err := s.proc.w.Write(data[written:])
				if n > 0 {
					written += n
				}
				if err != nil || n == 0 {
					return
				}
			}
		}
	}
}

func (s *session) waitLoop() {
	err := s.proc.cmd.Wait()
	code := int32(-1)
	if s.proc.cmd.ProcessState != nil {
		code = int32(s.proc.cmd.ProcessState.ExitCode())
	}
	s.proc.closeFDs()
	close(s.done)
	s.manager.log.Debug("terminal session exited", "session_id", s.id, "exit_code", code, "err", err)
	s.manager.finish(s, code)
}

func (s *session) terminate() {
	s.once.Do(func() {
		close(s.stop)
		if s.proc == nil || s.proc.cmd == nil || s.proc.cmd.Process == nil {
			return
		}
		pid := s.proc.cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		go func() {
			timer := time.NewTimer(killGrace)
			defer timer.Stop()
			select {
			case <-s.done:
			case <-timer.C:
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}()
	})
}

// startProcess tries a PTY first and falls back to pipes.
func startProcess(shell string, cols, rows int) (*process, error) {
	if p, err := startPTYProcess(shell, cols, rows); err == nil {
		return p, nil
	}
	return startPipeProcess(shell)
}

func startPipeProcess(shell string) (*process, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, err
	}
	cmd := exec.Command(shell)
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = outW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, err
	}
	_ = inR.Close()
	_ = outW.Close()
	return &process{cmd: cmd, r: outR, w: inW}, nil
}
