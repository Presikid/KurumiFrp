package childprocess

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

const helperEnv = "KFRP_CHILDPROC_TEST_HELPER"

// TestV010ChildProcessHelperProcess 不是真正的用例：父测试用同一份测试二进制
// 以 KFRP_CHILDPROC_TEST_HELPER=1 重新执行它，得到一个跨平台、确定长睡的子进程。
func TestV010ChildProcessHelperProcess(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		t.Skip("仅作为子进程 helper 使用")
	}
	time.Sleep(60 * time.Second)
}

// v010StartSleepingChild 启动一个长睡子进程并返回其 Wait 结果通道（Wait 已在 goroutine 中调用）。
func v010StartSleepingChild(t *testing.T) (*exec.Cmd, <-chan error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestV010ChildProcessHelperProcess$")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	// SysProcAttr 必须在 Start 之前设置（Unix 独立进程组 / Windows 独立进程组 + 无窗口）。
	Configure(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动子进程失败: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	return cmd, waitCh
}

// #60：Configure 之后 Terminate 必须让长睡子进程在 2 秒内退出。
// Windows 发行版进程没有控制台，Terminate 会降级为强制结束并返回原因（预期行为），
// 因此这里断言的是「进程确实退出」，而不是 Terminate 一定返回 nil。
func TestV010TerminateStopsLongRunningChild(t *testing.T) {
	// Windows 上 CreateProcess 新建的 Go 测试子进程对 CTRL_BREAK_EVENT 的响应不可靠：
	// GenerateConsoleCtrlEvent 可能在返回成功的同时子进程并不退出（实测 CI windows-latest），
	// 因此这里只在有确定语义的平台上断言「Terminate 后进程退出」。
	// 发行版真正的 Windows 路径是「没有控制台 → 事件投递失败 → Terminate 内部强制结束」，
	// 以及运行时 StopInstance 的 4 秒兜底 Kill，二者分别由 TestV010KillReapsChild 与 manager 测试覆盖。
	if runtime.GOOS == "windows" {
		t.Skip("Windows: CTRL_BREAK 投递语义不确定，Terminate 降级路径由 Kill 用例与运行时兜底覆盖")
	}
	cmd, waitCh := v010StartSleepingChild(t)
	defer func() { _ = Kill(cmd) }()

	if err := Terminate(cmd); err != nil {
		t.Logf("Terminate 降级为强制结束（跨平台预期）: %v", err)
	}
	select {
	case <-waitCh:
	case <-time.After(2 * time.Second):
		_ = Kill(cmd)
		t.Fatal("Terminate 后 2 秒内子进程仍未退出")
	}
}

// #60：Kill 必须直接结束子进程，Kill 本身不报错，Wait 也能被及时收割。
// 被信号/强制杀掉的子进程 Wait 必然返回 *exec.ExitError（这是进程的退出状态，不是 Wait 自身出错），
// 这里断言错误类型确实是 ExitError，而不是清理逻辑把 Wait 弄坏。
func TestV010KillReapsChild(t *testing.T) {
	cmd, waitCh := v010StartSleepingChild(t)

	if err := Kill(cmd); err != nil {
		t.Fatalf("Kill 失败: %v", err)
	}
	select {
	case err := <-waitCh:
		if err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("Kill 后 Wait 返回了非退出状态错误: %v", err)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Kill 后 2 秒内子进程仍未退出")
	}
}

// 空 cmd 是运行时（实例已退出/从未启动）会遇到的真实输入，任何平台都不得 panic。
func TestV010ConfigureTerminateKillNilSafe(t *testing.T) {
	Configure(nil)
	if err := Terminate(nil); err != nil {
		t.Fatalf("Terminate(nil) = %v, want nil", err)
	}
	if err := Kill(nil); err != nil {
		t.Fatalf("Kill(nil) = %v, want nil", err)
	}
}
