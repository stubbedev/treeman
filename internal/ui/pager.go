package ui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// errNoPager is startPager's failure when $PAGER is set empty, or is
// unset and less is not installed.
var errNoPager = errors.New("no pager: $PAGER is empty, or unset and less is not on $PATH")

// pager is a running pager process fed through its stdin.
type pager struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
}

func (p *pager) Write(b []byte) (int, error) { return p.stdin.Write(b) }

// Close ends the pager's input and waits for the person to quit it, so
// the shell prompt does not return under a pager still drawing.
func (p *pager) Close() error {
	if err := p.stdin.Close(); err != nil {
		return fmt.Errorf("close the pager's input: %w", err)
	}
	if err := p.cmd.Wait(); err != nil {
		return fmt.Errorf("wait for the pager %s: %w", p.cmd.Path, err)
	}
	return nil
}

// startPager starts the pager writing to out.
func startPager(out io.Writer) (*pager, error) {
	bin, args, ok := pagerCommand()
	if !ok {
		return nil, errNoPager
	}
	cmd := exec.Command(bin, args...) //nolint:noctx // interactive pager; lifetime managed by Close, not request ctx
	cmd.Stdout = out
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("connect to the pager %s: %w", bin, err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start the pager %s: %w", bin, err)
	}
	return &pager{cmd: cmd, stdin: stdin}, nil
}

// pagerCommand picks the pager: $PAGER verbatim (split on whitespace)
// when set, none when it is set empty, else `less -FRX` (quit when the
// output fits one screen, keep colours, leave the output on screen).
func pagerCommand() (string, []string, bool) {
	if v, set := os.LookupEnv("PAGER"); set {
		parts := strings.Fields(v)
		if len(parts) == 0 {
			return "", nil, false
		}
		return parts[0], parts[1:], true
	}
	if _, err := exec.LookPath("less"); err != nil {
		return "", nil, false
	}
	return "less", []string{"-FRX"}, true
}
