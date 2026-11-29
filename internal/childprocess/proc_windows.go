//go:build windows

package childprocess

import (
	"fmt"
	"os/exec"
	"syscall"
)

const (
	createNewProcessGroup = 0x00000200
	createNoWindow        = 0x08000000
	ctrlBreakEvent        = 1
)

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procGenerateConsoleEvent = kernel32.NewProc("GenerateConsoleCtrlEvent")
)

// Configure hides console windows and creates a dedicated process group on Windows.
func Configure(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow | createNewProcessGroup,
	}
}

// Terminate sends CTRL_BREAK_EVENT so frpc/frps can release remote ports cleanly before fallback Kill.
//
// 发行版 frpc/frps 以 -H=windowsgui 链接、没有控制台，GenerateConsoleCtrlEvent 必然失败（#18）。
// 这里不再把失败吞掉：改为强制结束并返回降级原因，由调用方写进实例日志，用户才能看懂为什么
// 日志里没有优雅退出的收尾行，而不是以为「优雅停止成功了」。
func Terminate(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	r1, _, callErr := procGenerateConsoleEvent.Call(uintptr(ctrlBreakEvent), uintptr(uint32(cmd.Process.Pid)))
	if r1 != 0 {
		return nil
	}
	reason := "当前进程没有可投递的控制台事件"
	if errno, ok := callErr.(syscall.Errno); ok && errno != 0 {
		reason = errno.Error()
	}
	if err := cmd.Process.Kill(); err != nil {
		return fmt.Errorf("优雅停止不可用（%s），强制结束也失败: %w", reason, err)
	}
	return fmt.Errorf("优雅停止不可用（%s），已改用强制结束", reason)
}

// Kill forcefully terminates the child process on Windows.
func Kill(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
