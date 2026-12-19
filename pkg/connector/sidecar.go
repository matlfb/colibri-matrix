package connector

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

// Sidecar runs the Node process that speaks Colibri (sidecar/index.mjs) and talks to it in
// JSON lines over stdin/stdout. It restarts the process when it dies.
type Sidecar struct {
	Node    string
	Script  string
	Env     []string
	Log     zerolog.Logger
	OnEvent func(name, login string, data json.RawMessage)
	// Runs after the process (re)started and said it's ready.
	OnReady func()

	nextID  atomic.Int64
	lock    sync.Mutex
	stdin   io.WriteCloser
	waiters map[int64]chan rpcResponse
	ready   chan struct{}
	stopped atomic.Bool

	// Events are handed to OnEvent from their own goroutine, in order, so a slow handler
	// (one waiting on a sidecar call, like an avatar download) never stops the reader
	// from reading that call's answer.
	evLock   sync.Mutex
	evQueue  []sidecarEvent
	evSignal chan struct{}
	evOnce   sync.Once
}

type sidecarEvent struct {
	name, login string
	data        json.RawMessage
}

func (s *Sidecar) pushEvent(name, login string, data json.RawMessage) {
	s.evOnce.Do(func() {
		s.evSignal = make(chan struct{}, 1)
		go s.dispatchEvents()
	})
	s.evLock.Lock()
	s.evQueue = append(s.evQueue, sidecarEvent{name, login, data})
	s.evLock.Unlock()
	select {
	case s.evSignal <- struct{}{}:
	default:
	}
}

func (s *Sidecar) dispatchEvents() {
	for range s.evSignal {
		for {
			s.evLock.Lock()
			if len(s.evQueue) == 0 {
				s.evQueue = nil
				s.evLock.Unlock()
				break
			}
			ev := s.evQueue[0]
			s.evQueue = s.evQueue[1:]
			s.evLock.Unlock()
			s.OnEvent(ev.name, ev.login, ev.data)
		}
	}
}

type rpcResponse struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *SidecarError   `json:"error"`
	Event  string          `json:"event"`
	Login  string          `json:"login"`
	Data   json.RawMessage `json:"data"`
}

type SidecarError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *SidecarError) Error() string { return e.Message }

var ErrSidecarDown = errors.New("the Colibri connection process is not running")

func IsCode(err error, code string) bool {
	var se *SidecarError
	return errors.As(err, &se) && se.Code == code
}

func (s *Sidecar) Start() {
	s.waiters = make(map[int64]chan rpcResponse)
	s.ready = make(chan struct{})
	go s.loop()
}

func (s *Sidecar) Stop() {
	s.stopped.Store(true)
	s.lock.Lock()
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	s.lock.Unlock()
}

func (s *Sidecar) loop() {
	backoff := time.Second
	for !s.stopped.Load() {
		started := time.Now()
		err := s.runOnce()
		if s.stopped.Load() {
			return
		}
		s.Log.Error().Err(err).Msg("Colibri sidecar exited, restarting")
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		time.Sleep(backoff)
		backoff = min(backoff*2, time.Minute)
	}
}

func (s *Sidecar) runOnce() error {
	cmd := exec.Command(s.Node, s.Script)
	cmd.Env = append(os.Environ(), s.Env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	s.lock.Lock()
	s.stdin = stdin
	s.lock.Unlock()

	go s.readLogs(stderr)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for scanner.Scan() {
		var msg rpcResponse
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			s.Log.Warn().Err(err).Msg("Bad line from the Colibri sidecar")
			continue
		}
		if msg.Event != "" {
			if msg.Event == "ready" {
				s.lock.Lock()
				select {
				case <-s.ready:
				default:
					close(s.ready)
				}
				s.lock.Unlock()
				if s.OnReady != nil {
					go s.OnReady()
				}
				continue
			}
			if s.OnEvent != nil {
				s.pushEvent(msg.Event, msg.Login, msg.Data)
			}
			continue
		}
		s.lock.Lock()
		ch := s.waiters[msg.ID]
		delete(s.waiters, msg.ID)
		s.lock.Unlock()
		if ch != nil {
			ch <- msg
		}
	}
	err = cmd.Wait()
	// Fail every call still waiting, and wait for the next "ready".
	s.lock.Lock()
	s.stdin = nil
	for id, ch := range s.waiters {
		ch <- rpcResponse{ID: id, Error: &SidecarError{Code: "sidecar_down", Message: ErrSidecarDown.Error()}}
		delete(s.waiters, id)
	}
	s.ready = make(chan struct{})
	s.lock.Unlock()
	if err == nil {
		err = errors.New("exited")
	}
	return err
}

func (s *Sidecar) readLogs(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		var line struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}
		raw := scanner.Bytes()
		if json.Unmarshal(raw, &line) != nil || line.Msg == "" {
			s.Log.Debug().Str("line", string(raw)).Msg("Sidecar output")
			continue
		}
		var extra map[string]any
		_ = json.Unmarshal(raw, &extra)
		delete(extra, "level")
		delete(extra, "msg")
		level, err := zerolog.ParseLevel(line.Level)
		if err != nil || level == zerolog.NoLevel {
			level = zerolog.InfoLevel
		}
		s.Log.WithLevel(level).Fields(extra).Msg(line.Msg)
	}
}

// Call runs a sidecar method and decodes its result into out (which may be nil).
func (s *Sidecar) Call(ctx context.Context, method string, params any, out any) error {
	s.lock.Lock()
	ready := s.ready
	s.lock.Unlock()
	select {
	case <-ready:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(30 * time.Second):
		return ErrSidecarDown
	}
	id := s.nextID.Add(1)
	line, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	ch := make(chan rpcResponse, 1)
	s.lock.Lock()
	if s.stdin == nil {
		s.lock.Unlock()
		return ErrSidecarDown
	}
	s.waiters[id] = ch
	_, err = s.stdin.Write(append(line, '\n'))
	s.lock.Unlock()
	if err != nil {
		s.lock.Lock()
		delete(s.waiters, id)
		s.lock.Unlock()
		return fmt.Errorf("failed to write to the sidecar: %w", err)
	}
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	case <-ctx.Done():
		s.lock.Lock()
		delete(s.waiters, id)
		s.lock.Unlock()
		return ctx.Err()
	}
}
