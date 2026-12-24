// Package capture runs commands and keeps their output within bounds.
//
// What pumi runs prints little: a list of containers, a digest, a verdict as JSON. But that output comes from the
// Runner VM, or is made of what a registry sent, and pumi trusts neither to be brief: without a bound, one command
// could fill the memory of the host.
package capture

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

// ErrTooLong is the error of a command that wrote more to its standard output than its caller keeps.
var ErrTooLong = errors.New("the command wrote more output than pumi keeps")

// waitDelay bounds the wait for the output once the command has ended or was killed, in case something it started
// still holds the pipes.
const waitDelay = 10 * time.Second

// Run runs cmd and returns what it wrote to its standard output and to its standard error.
//
// At most maxOut bytes of the standard output are kept. A command that writes more is killed and Run fails with
// ErrTooLong: a part of a list must not be taken for the whole. The standard error only goes into error messages, so
// its first maxErr bytes are kept and the rest is dropped.
func Run(cmd *exec.Cmd, maxOut, maxErr int) (stdout, stderr []byte, err error) {
	// The copying starts after the process did, so Process is set when over is called.
	out := &bounded{max: maxOut, over: func() { _ = cmd.Process.Kill() }}
	errOut := &head{max: maxErr}
	cmd.Stdout, cmd.Stderr = out, errOut
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = waitDelay
	}
	err = cmd.Run()
	if out.exceeded {
		return nil, errOut.buf.Bytes(), fmt.Errorf("%w (%d bytes)", ErrTooLong, maxOut)
	}
	return out.buf.Bytes(), errOut.buf.Bytes(), err
}

// bounded keeps what is written to it while that is at most max bytes. The first write over that calls over, and that
// write and all later ones fail.
type bounded struct {
	buf      bytes.Buffer
	max      int
	exceeded bool
	over     func()
}

func (b *bounded) Write(p []byte) (int, error) {
	if !b.exceeded && b.buf.Len()+len(p) <= b.max {
		return b.buf.Write(p)
	}
	if !b.exceeded {
		b.exceeded = true
		b.over()
	}
	return 0, ErrTooLong
}

// head keeps the first max bytes written to it and drops the rest, so that the writer goes on.
type head struct {
	buf bytes.Buffer
	max int
}

func (h *head) Write(p []byte) (int, error) {
	if room := h.max - h.buf.Len(); room > 0 {
		h.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}
