package bash

import (
	"HsServer/notifier"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
	shellwords "github.com/mattn/go-shellwords"
	"golang.org/x/sys/unix"
)

var (
	shellx = shellwords.NewParser()
)

func BashEscape(s string) string {
	if s == "" {
		return "''"
	}
	var b []byte
	b = append(b, '\'')
	for i := 0; i < len(s); i++ {
		if s[i] == '\'' {
			b = append(b, []byte(`'\''`)...)
		} else {
			b = append(b, s[i])
		}
	}
	b = append(b, '\'')
	return string(b)
}

type PTYProc struct {
	proc    *exec.Cmd
	ptmx    *os.File
	ptsPath string

	readDone  chan struct{}
	procDone  chan struct{}
	bashReady *notifier.Notifier

	timeout time.Duration
	mu      RMutex
	buf     bytes.Buffer
	debug   int

	errno    int
	tailData []byte
}

const promptSuffix = "HideSand# "

var env = map[string]string{
	"PROMPT_COMMAND": `rc=$?; if [ $rc -ne 0 ]; then printf "%d|" "$rc"; fi`,
	"PS1":            promptSuffix,
	"HISTCONTROL":    `ignoreboth`,
	"HISTFILE":       `/dev/null`,
}

func (p *PTYProc) Close() {
	_ = unix.IoctlSetPointerInt(int(p.ptmx.Fd()), unix.TIOCVHANGUP, 0)
	_ = syscall.Kill(-p.proc.Process.Pid, syscall.SIGTERM)
	_ = p.ptmx.Close()
	p.proc.Wait()
}

func looksLikeFormat(s string) bool {
	if !strings.Contains(s, "%") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			if i+1 < len(s) && s[i+1] == '%' {
				i++
				continue
			}
			return true
		}
	}
	return false
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, v := range ss {
		out[i] = v
	}
	return out
}

func New(args ...string) (*PTYProc, error) {
	var argv []string

	switch {
	case len(args) == 0:
		argv = []string{"/bin/bash", "--noprofile", "--norc", "-i"}
	case len(args) == 1:
		parsed, err := shellx.Parse(args[0])
		if err != nil {
			return nil, err
		}
		argv = parsed
	case len(args) > 1 && looksLikeFormat(args[0]):
		cmdline := fmt.Sprintf(args[0], toAny(args[1:])...)
		parser := shellwords.NewParser()
		parsed, err := parser.Parse(cmdline)
		if err != nil {
			return nil, err
		}
		argv = parsed
	default:
		argv = append([]string(nil), args...)
	}

	if len(argv) == 0 {
		return nil, errors.New("empty argv after parsing")
	}

	ptmx, pts, err := pty.Open()
	if err != nil {
		return nil, err
	}

	proc := exec.Command(argv[0], argv[1:]...)
	proc.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
	}
	proc.Stdout = pts
	proc.Stderr = pts
	proc.Stdin = pts

	var envList []string
	for k, v := range env {
		envList = append(envList, fmt.Sprintf(`%s=%s`, k, v))
	}
	proc.Env = append(os.Environ(), envList...)
	err = proc.Start()
	if err != nil {
		_ = ptmx.Close()
		_ = pts.Close()
		return nil, err
	}

	p := &PTYProc{
		proc:      proc,
		ptmx:      ptmx,
		ptsPath:   pts.Name(),
		readDone:  make(chan struct{}),
		procDone:  make(chan struct{}),
		bashReady: notifier.New(),
		timeout:   5 * time.Second,
		debug:     0,
	}
	_ = pts.Close()

	go p.readLoop()
	p.bashReady.WaitTimeout(5 * time.Second)
	return p, nil
}

func (p *PTYProc) readLoop() {
	buf := make([]byte, 4096)
	for {
		n, err := p.ptmx.Read(buf)
		if n > 0 {
			p.mu.Lock()
			p.buf.Write(buf[:n])
			if p.debug > 6 {
				os.Stderr.Write(buf[:n])
			}
			p.tailData = keepTail(p.tailData, buf[:n], tailWin)
			if bytes.HasSuffix(p.tailData, []byte(promptSuffix)) {
				p.errno = nb(p.tailData)
				p.tailData = p.tailData[:0]
				p.bashReady.Signal()
			}
			p.mu.Unlock()
		}

		if err != nil {
			break
		}
	}
}

func (p *PTYProc) RunResetEnv() *PTYProc {
	p.ImportEnv(env).WaitReady(5 * time.Second)
	return p
}

func (p *PTYProc) Run(command string, args ...any) string {
	cmd := fmt.Sprintf(command, args...)
	out := p.WriteLine(cmd).WaitResult()
	if p.Errno() != 0 {
		panic(fmt.Sprintf("command failed: %q, errno=%d, output=%q", cmd, p.Errno(), out))
	}
	return out
}

func (p *PTYProc) ImportEnv(vars map[string]string) *PTYProc {
	parts := make([]string, 0, len(vars))
	for k, v := range vars {
		parts = append(parts, fmt.Sprintf(`export %s='%s'`, k, v))
	}
	return p.WriteLine(strings.Join(parts, "; "))
}

func (p *PTYProc) Errno() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.errno
}

func nb(b []byte) int {
	i := bytes.LastIndexByte(b, '\n')
	if i < 0 {
		return 0
	}
	rest := b[i+1:]
	j := bytes.IndexByte(rest, '|')
	if j < 0 {
		return 0
	}
	seg := rest[:j]
	if len(seg) == 0 {
		return 0
	}
	n := 0
	for _, c := range seg {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func (p *PTYProc) Timeout(timeout time.Duration) *PTYProc {
	p.timeout = timeout
	return p
}

func (p *PTYProc) EnableDebug() *PTYProc {
	p.debug = 6
	return p
}

func (p *PTYProc) Debug(level int) *PTYProc {
	p.debug = level
	return p
}

func (p *PTYProc) WaitReady(timeout ...time.Duration) bool {
	d := p.timeout
	if len(timeout) > 0 {
		d = timeout[0]
	}
	return p.bashReady.WaitTimeout(d)
}

func (p *PTYProc) WaitResult() string {
	if !p.WaitReady() {
		panic("WaitResult: timeout waiting for shell to be ready")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.buf.Bytes()
	ps := []byte(promptSuffix)

	tail := bytes.LastIndex(b, ps)
	if tail < 0 {
		return string(b)
	}

	endNL := bytes.LastIndexByte(b[:tail], '\n')
	if endNL < 0 {
		return ""
	}
	end := endNL
	if end > 0 && b[end-1] == '\r' {
		end--
	}

	prev := bytes.LastIndex(b[:end], ps)
	if prev < 0 {
		return string(b[:end])
	}

	nextNLRel := bytes.IndexByte(b[prev:], '\n')
	if nextNLRel < 0 {
		return ""
	}
	start := prev + nextNLRel + 1
	if start < len(b) && b[start] == '\r' {
		start++
	}

	if start >= end {
		return ""
	}

	return string(b[start:end])
}

const tailWin = 15

func keepTail(oldTail, chunk []byte, max int) []byte {
	if max <= 0 {
		return nil
	}
	if len(chunk) >= max {
		return append([]byte(nil), chunk[len(chunk)-max:]...)
	}
	needFromOld := max - len(chunk)
	if needFromOld > len(oldTail) {
		needFromOld = len(oldTail)
	}
	out := make([]byte, 0, needFromOld+len(chunk))
	out = append(out, oldTail[len(oldTail)-needFromOld:]...)
	out = append(out, chunk...)
	return out
}

func (p *PTYProc) WaitOutput(substr string) bool {
	needle := []rune(substr)
	if len(needle) == 0 {
		return true
	}

	lps := make([]int, len(needle))
	for i, j := 1, 0; i < len(needle); {
		if needle[i] == needle[j] {
			j++
			lps[i] = j
			i++
		} else if j > 0 {
			j = lps[j-1]
		} else {
			lps[i] = 0
			i++
		}
	}

	ticker := time.NewTicker(60 * time.Millisecond)
	timer := time.NewTimer(99999 * time.Second)
	defer ticker.Stop()
	defer timer.Stop()

	lastLen := 0
	matched := 0

	for {
		select {
		case <-ticker.C:
			out := p.PeekNextOutput()
			if len(out) <= lastLen {
				continue
			}
			inc := out[lastLen:]
			lastLen = len(out)

			if p.debug > 5 {
				fmt.Fprint(os.Stderr, inc)
			}
			for _, b := range inc {
				for matched > 0 && b != needle[matched] {
					matched = lps[matched-1]
				}
				if b == needle[matched] {
					matched++
					if matched == len(needle) {
						return true
					}
				}
			}

		case <-timer.C:
			return false
		}
	}
}

func (p *PTYProc) Write(b []byte) *PTYProc {
	p.bashReady.Reset()

	total := 0
	for total < len(b) {
		n, err := p.ptmx.Write(b[total:])
		if err != nil {
			panic("Write failed: " + err.Error())
		}
		if n == 0 {
			panic("Write failed: wrote 0 bytes without error")
		}
		total += n
	}

	return p
}

func (p *PTYProc) WriteLine(s string) *PTYProc {
	return p.Write([]byte(s + "\n"))
}

func (p *PTYProc) SendCtrlC() *PTYProc {
	return p.Write([]byte{3}) // ASCII ETX
}

func (p *PTYProc) SendCtrlZ() *PTYProc {
	return p.Write([]byte{26})
}
func (p *PTYProc) Background() *PTYProc {
	p.Write([]byte{26}).WaitReady() // ASCII SUB (^Z)
	p.WriteLine("bg").WaitReady()
	return p
}

func (p *PTYProc) GetNextOutput() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.buf.Bytes()
	out := string(b)
	p.buf.Reset()
	return out
}

func (p *PTYProc) PeekNextOutput() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.buf.Bytes()
	return string(b)
}

func (p *PTYProc) ForegroundPGID() (int, error) {
	fd, err := unix.Open(p.ptsPath, unix.O_RDONLY|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	return unix.IoctlGetInt(fd, unix.TIOCGPGRP)
}

func (p *PTYProc) SignalForeground(sig unix.Signal) error {
	pgid, err := p.ForegroundPGID()
	if err != nil {
		return err
	}
	return unix.Kill(-pgid, sig)
}
