//go:build !linux

package terminal

import "errors"

func startPTYProcess(shell string, cols, rows int) (*process, error) {
	return nil, errors.New("pty unsupported on this platform")
}
