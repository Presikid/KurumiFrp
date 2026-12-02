//go:build !windows

package childprocess

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// Configure isolates child frpc/frps processes in their own process group on Unix.
func Configure(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

// Terminate sends SIGTERM to the entire child process group for graceful shutdown.
// 返回非 nil 意味着优雅停止没能投递出去（调用方会把它写进实例日志，不再静默）；
// 进程已经自己退出（ESRCH / ErrProcessDone）视为成功，避免无意义的告警。
func Terminate(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	return nil
}

// Kill forcefully terminates the child process group.
func Kill(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	return cmd.Process.Kill()
}
