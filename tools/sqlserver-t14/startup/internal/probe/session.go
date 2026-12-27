// Package probe exercises the fixed MCP stdio contract without retaining raw child output.
package probe

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"reflect"
	"regexp"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

//go:embed cases.json fixture/* fixture.sha256
var assets embed.FS

type step struct {
	Request map[string]any
	Result  any
	Body    any
}
type Session struct {
	StartErrno          uint64 `json:",omitempty"`
	PID                 int
	Step                string
	Send                string
	Responses           int
	EOF, Forced, Reaped bool
	Exit                *int
	StartUTC, EndUTC    string
	Failure, Cleanup    string
}

const Canary = "T14_SYNTHETIC_PRIVATE_MARKER"

var secretPattern = regexp.MustCompile(`(?i)T14_SYNTHETIC_PRIVATE_MARKER|sqlserver://|-----BEGIN [^"]*PRIVATE KEY-----|"(password|access_token|authorization)"[[:space:]]*:`)

const maxOutput = 1 << 20

// Decode one complete UTF-8 JSON value, preserving numbers and rejecting duplicate keys.
func value(d *json.Decoder) (any, error) {
	t, e := d.Token()
	if e != nil {
		return nil, e
	}
	switch t {
	case json.Delim('{'):
		obj := map[string]any{}
		for d.More() {
			k, e := d.Token()
			if e != nil {
				return nil, e
			}
			name, ok := k.(string)
			if !ok {
				return nil, errors.New("key")
			}
			if _, ok = obj[name]; ok {
				return nil, errors.New("duplicate key")
			}
			v, e := value(d)
			if e != nil {
				return nil, e
			}
			obj[name] = v
		}
		_, e = d.Token()
		return obj, e
	case json.Delim('['):
		a := []any{}
		for d.More() {
			v, e := value(d)
			if e != nil {
				return nil, e
			}
			a = append(a, v)
		}
		_, e = d.Token()
		return a, e
	default:
		return t, nil
	}
}
func decode(raw []byte) (any, error) {
	if !utf8.Valid(raw) {
		return nil, errors.New("UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, e := value(d)
	if e != nil {
		return nil, e
	}
	if _, e = d.Token(); e != io.EOF {
		return nil, errors.New("trailing data")
	}
	return v, nil
}
func matches(raw []byte, s step) bool {
	v, e := decode(raw)
	if e != nil {
		return false
	}
	m, ok := v.(map[string]any)
	if !ok || len(m) != 3 || m["jsonrpc"] != "2.0" || !reflect.DeepEqual(m["id"], s.Request["id"]) {
		return false
	}
	if s.Body == nil {
		return reflect.DeepEqual(m["result"], s.Result)
	}
	r, ok := m["result"].(map[string]any)
	if !ok || len(r) != 2 || !reflect.DeepEqual(r["structuredContent"], s.Body) {
		return false
	}
	c, ok := r["content"].([]any)
	if !ok || len(c) != 1 {
		return false
	}
	entry, ok := c[0].(map[string]any)
	if !ok || len(entry) != 2 || entry["type"] != "text" {
		return false
	}
	txt, ok := entry["text"].(string)
	if !ok {
		return false
	}
	parsed, e := decode([]byte(txt))
	return e == nil && reflect.DeepEqual(parsed, s.Body)
}

type monitor struct {
	sync.Mutex
	changed, failed                   chan struct{}
	first                             string
	pending                           *step
	ready, stopping, stopped, matched bool
}

func (m *monitor) wake() {
	select {
	case m.changed <- struct{}{}:
	default:
	}
}
func (m *monitor) fail(s string) {
	if m.first == "" {
		m.first = s
		close(m.failed)
	}
	m.wake()
}

type stream struct {
	m      *monitor
	stderr bool
	tail   []byte
	total  int
}

func (w *stream) Write(data []byte) (int, error) {
	m := w.m
	m.Lock()
	defer m.Unlock()
	n := len(data)
	if m.first != "" {
		return n, nil
	}
	w.total += n
	if w.total > maxOutput {
		m.fail("stream limit")
		return n, nil
	}
	if !w.stderr && m.pending == nil {
		m.fail("unsolicited stdout")
		return n, nil
	}
	w.tail = append(w.tail, data...)
	for {
		i := bytes.IndexByte(w.tail, '\n')
		if i < 0 {
			break
		}
		if i > 65536 {
			m.fail("frame limit")
			break
		}
		line := w.tail[:i]
		w.tail = w.tail[i+1:]
		if secretPattern.Match(line) {
			m.fail("privacy")
			break
		}
		if w.stderr {
			v, e := decode(line)
			event, ok := v.(map[string]any)
			if e != nil || !ok {
				m.fail("stderr format")
				break
			}
			normalized, _ := json.Marshal(event)
			if secretPattern.Match(normalized) {
				m.fail("privacy")
				break
			}
			switch event["msg"] {
			case "starting", "config_loaded", "api_config_loaded":
			case "mcp_stdio_starting":
				if m.ready || event["api"] != "t14" {
					m.fail("startup event")
					break
				}
				m.ready = true
			case "mcp_stdio_stopped":
				if !m.stopping || m.stopped || event["api"] != "t14" {
					m.fail("stop event")
					break
				}
				m.stopped = true
			default:
				m.fail("unexpected stderr event")
			}
			if event["level"] != "INFO" {
				m.fail("stderr level")
			}
		} else {
			if m.pending == nil {
				m.fail("extra stdout")
				break
			}
			if !matches(line, *m.pending) {
				m.fail("response mismatch")
				break
			}
			m.pending = nil
			m.matched = true
			if len(w.tail) > 0 {
				m.fail("extra stdout")
				break
			}
		}
		m.wake()
	}
	if len(w.tail) > 65536 {
		m.fail("frame limit")
	}
	return n, nil
}

type child struct {
	cmd      *exec.Cmd
	in       io.WriteCloser
	m        *monitor
	out, log *stream
	done     chan struct{}
	waitErr  error
	limit    time.Duration
}

func (c *child) wait(deadline time.Time, ready func() bool) error {
	for {
		if time.Until(deadline) <= 0 {
			return errors.New("deadline")
		}
		c.m.Lock()
		first, ok := c.m.first, ready()
		c.m.Unlock()
		if first != "" {
			return errors.New(first)
		}
		select {
		case <-c.done:
			return errors.New("early exit")
		default:
		}
		if ok {
			return nil
		}
		select {
		case <-c.m.changed:
		case <-c.done:
			return errors.New("early exit")
		case <-time.After(time.Until(deadline)):
			return errors.New("deadline")
		}
	}
}

// Let the reader drain pre-existing bytes while no request owns stdout.
func (c *child) quiet() error {
	select {
	case <-c.m.failed:
		return errors.New(c.m.first)
	case <-c.done:
		return errors.New("early exit")
	case <-time.After(25 * time.Millisecond):
		return nil
	}
}
func (c *child) exchange(s step, r *Session) error {
	deadline := time.Now().Add(c.limit)
	r.Step = s.Request["method"].(string)
	r.Send = "unsent"
	if e := c.quiet(); e != nil {
		return e
	}
	packet, e := json.Marshal(s.Request)
	if e != nil {
		return errors.New("request encoding")
	}
	c.m.Lock()
	if c.m.first != "" {
		e = errors.New(c.m.first)
	} else if c.m.pending != nil || len(c.out.tail) > 0 {
		e = errors.New("request boundary")
	} else {
		c.m.matched = false
		if s.Request["id"] != nil {
			c.m.pending = &s
		}
	}
	c.m.Unlock()
	if e != nil {
		return e
	}
	select {
	case <-c.done:
		return errors.New("early exit")
	default:
	}
	sent := make(chan error, 1)
	r.Send = "unknown"
	go func() { _, e := c.in.Write(append(packet, '\n')); sent <- e }()
	select {
	case <-c.m.failed:
		return errors.New(c.m.first)
	case e := <-sent:
		if e != nil {
			return errors.New("write")
		}
	case <-c.done:
		return errors.New("early exit")
	case <-time.After(time.Until(deadline)):
		return errors.New("send deadline")
	}
	r.Send = "sent"
	if time.Until(deadline) <= 0 {
		return errors.New("deadline")
	}
	if s.Request["id"] == nil {
		return nil
	}
	if e = c.wait(deadline, func() bool { return c.m.matched }); e != nil {
		return e
	}
	r.Responses++
	return nil
}
func (c *child) finish(r *Session) error {
	if e := c.quiet(); e != nil {
		return e
	}
	c.m.Lock()
	c.m.stopping = true
	c.m.Unlock()
	if e := c.in.Close(); e != nil {
		return errors.New("stdin close")
	}
	r.EOF = true
	select {
	case <-c.done:
	case <-time.After(c.limit):
		return errors.New("EOF deadline")
	}
	c.m.Lock()
	defer c.m.Unlock()
	if c.m.first != "" {
		return errors.New(c.m.first)
	}
	if c.waitErr != nil || !c.m.stopped || len(c.log.tail) != 0 || len(c.out.tail) != 0 {
		return errors.New("EOF or exit")
	}
	return nil
}
func (c *child) reap(r *Session) {
	select {
	case <-c.done:
	default:
		r.Forced = true
		_ = c.cmd.Process.Kill()
	}
	select {
	case <-c.done:
		r.Reaped = true
		code := c.cmd.ProcessState.ExitCode()
		r.Exit = &code
	case <-time.After(3 * time.Second):
		r.Cleanup = "unreaped"
	}
}

func cases() ([]step, error) {
	raw, e := assets.ReadFile("cases.json")
	if e != nil {
		return nil, e
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var seq []step
	e = d.Decode(&seq)
	if e != nil || len(seq) != 5 {
		return nil, errors.New("case definition")
	}
	return seq, nil
}
func exercise(cmd *exec.Cmd, limit time.Duration, seq []step) (r Session) {
	r.StartUTC = time.Now().UTC().Format(time.RFC3339Nano)
	defer func() { r.EndUTC = time.Now().UTC().Format(time.RFC3339Nano) }()
	r.Step = "start"
	r.Send = "unsent"
	m := &monitor{changed: make(chan struct{}, 1), failed: make(chan struct{})}
	c := &child{cmd: cmd, m: m, done: make(chan struct{}), limit: limit, out: &stream{m: m}, log: &stream{m: m, stderr: true}}
	cmd.Stdout = c.out
	cmd.Stderr = c.log
	cmd.WaitDelay = time.Second
	var e error
	if c.in, e = cmd.StdinPipe(); e != nil {
		r.Failure = "stdin pipe"
		return
	}
	if e = cmd.Start(); e != nil {
		_ = c.in.Close()
		r.Failure = "start failed"
		var errno syscall.Errno
		if errors.As(e, &errno) {
			r.StartErrno = uint64(errno)
		}
		return
	}
	r.PID = cmd.Process.Pid
	go func() { c.waitErr = cmd.Wait(); close(c.done) }()
	defer c.reap(&r)
	r.Step = "ready"
	e = c.wait(time.Now().Add(limit), func() bool { return m.ready })
	for _, s := range seq {
		if e != nil {
			break
		}
		e = c.exchange(s, &r)
	}
	if e == nil {
		r.Step = "EOF"
		e = c.finish(&r)
	}
	if e != nil {
		r.Failure = e.Error()
		m.Lock()
		if m.first != "" {
			r.Failure = m.first
		}
		m.Unlock()
	}
	return
}
