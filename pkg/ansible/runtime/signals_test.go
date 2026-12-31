//go:build linux
// +build linux

package runtime

import (
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func resetSignalState(t *testing.T) {
	t.Helper()
	preExitHookMu.Lock()
	preExitHook = nil
	preExitOnce = sync.Once{}
	preExitHookMu.Unlock()

	globalCriticalSection.mu.Lock()
	globalCriticalSection.inCritical = false
	globalCriticalSection.pendingExit = false
	globalCriticalSection.description = ""
	globalCriticalSection.exitCode = 0
	globalCriticalSection.exiting = false
	globalCriticalSection.mu.Unlock()

	exitFunc = os.Exit
}

func TestRunProtectedCommandReturnsOutput(t *testing.T) {
	out, err := runProtectedCommand("echo", "hello-from-protected-command")
	if err != nil {
		t.Fatalf("runProtectedCommand() error = %v", err)
	}
	if !strings.Contains(string(out), "hello-from-protected-command") {
		t.Fatalf("runProtectedCommand() output = %q, want it to contain expected text", out)
	}
}

func TestRunProtectedCommandSurfacesFailureOutput(t *testing.T) {
	_, err := runProtectedCommand("false")
	if err == nil {
		t.Fatal("runProtectedCommand() error = nil, want non-nil for a failing command")
	}
}

func TestPreExitHookRunsBeforeExitOnSignal(t *testing.T) {
	resetSignalState(t)
	defer resetSignalState(t)

	var (
		hookRan  bool
		order    []string
		exited   bool
		exitCode int
		testMu   sync.Mutex
	)

	SetPreExitHook(func() error {
		testMu.Lock()
		defer testMu.Unlock()
		hookRan = true
		order = append(order, "hook")
		return nil
	})

	exitFunc = func(code int) {
		testMu.Lock()
		defer testMu.Unlock()
		exited = true
		exitCode = code
		order = append(order, "exit")
	}

	handleSignal(os.Interrupt)

	testMu.Lock()
	defer testMu.Unlock()

	if !hookRan {
		t.Fatal("pre-exit hook did not run")
	}
	if !exited {
		t.Fatal("exitFunc was not called")
	}
	if exitCode != 130 {
		t.Fatalf("exitCode = %d, want 130", exitCode)
	}
	if len(order) != 2 || order[0] != "hook" || order[1] != "exit" {
		t.Fatalf("order = %v, want [hook, exit]", order)
	}
}

func TestPreExitHookRunsOnlyOnce(t *testing.T) {
	resetSignalState(t)
	defer resetSignalState(t)

	var count int32
	SetPreExitHook(func() error {
		atomic.AddInt32(&count, 1)
		return nil
	})

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runPreExitHook()
		}()
	}
	wg.Wait()

	if got := atomic.LoadInt32(&count); got != 1 {
		t.Fatalf("hook ran %d times, want exactly 1", got)
	}
}

func TestPreExitHookRunsOnExitCriticalSection(t *testing.T) {
	resetSignalState(t)
	defer resetSignalState(t)

	var (
		hookRan  bool
		exited   bool
		exitCode int
	)

	SetPreExitHook(func() error {
		hookRan = true
		return nil
	})

	exitFunc = func(code int) {
		exited = true
		exitCode = code
	}

	EnterCriticalSection("test-critical-op")
	handleSignal(syscall.SIGTERM)

	if hookRan {
		t.Fatal("hook ran while still inside critical section")
	}
	if exited {
		t.Fatal("exited while still inside critical section")
	}

	didExit := ExitCriticalSection()
	if !didExit {
		t.Fatal("ExitCriticalSection returned false, want true when pending exit")
	}
	if !hookRan {
		t.Fatal("hook did not run after ExitCriticalSection")
	}
	if !exited || exitCode != 143 {
		t.Fatalf("exitFunc called = %v, exitCode = %d, want true, 143", exited, exitCode)
	}
}

func TestFailedPreExitHookForcesExitCodeOne(t *testing.T) {
	resetSignalState(t)
	defer resetSignalState(t)

	SetPreExitHook(func() error {
		return errors.New("cleanup failed")
	})

	var exitCode int
	exitFunc = func(code int) {
		exitCode = code
	}

	handleSignal(os.Interrupt)

	if exitCode != 1 {
		t.Fatalf("exitCode = %d, want 1 when pre-exit hook fails", exitCode)
	}
}

func TestSuccessfulPreExitHookPreservesSignalExitCode(t *testing.T) {
	resetSignalState(t)
	defer resetSignalState(t)

	SetPreExitHook(func() error {
		return nil
	})

	var exitCode int
	exitFunc = func(code int) {
		exitCode = code
	}

	handleSignal(os.Interrupt)

	if exitCode != 130 {
		t.Fatalf("exitCode = %d, want 130 when pre-exit hook succeeds", exitCode)
	}
}

func TestNilPreExitHookIsSafeNoOp(t *testing.T) {
	resetSignalState(t)
	defer resetSignalState(t)

	runPreExitHook()
}

func TestForceExitDoesNotRunHook(t *testing.T) {
	resetSignalState(t)
	defer resetSignalState(t)

	var hookRan bool
	SetPreExitHook(func() error {
		hookRan = true
		return nil
	})

	var exitCode int
	exitFunc = func(code int) {
		exitCode = code
	}

	EnterCriticalSection("test-op")
	handleSignal(os.Interrupt)
	handleSignal(os.Interrupt)

	if hookRan {
		t.Fatal("force exit should not run pre-exit hook")
	}
	if exitCode != 130 {
		t.Fatalf("exitCode = %d, want 130", exitCode)
	}
}

func TestSecondSignalDuringExitCleanupForcesImmediateExit(t *testing.T) {
	resetSignalState(t)
	defer resetSignalState(t)

	hookStarted := make(chan struct{})
	hookBlock := make(chan struct{})

	SetPreExitHook(func() error {
		close(hookStarted)
		<-hookBlock
		return nil
	})

	exitCodes := make(chan int, 2)
	exitFunc = func(code int) { exitCodes <- code }

	// Deliver signals through a channel, the same way the OS does.
	sigs := make(chan os.Signal, 1)
	defer close(sigs)
	go dispatchSignals(sigs)

	// First signal triggers non-critical exit and runs hook
	sigs <- os.Interrupt
	<-hookStarted

	// Second signal lands while hook is blocked
	sigs <- syscall.SIGTERM

	select {
	case code := <-exitCodes:
		if code != 143 {
			t.Fatalf("force exit code = %d, want 143", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second signal during exit cleanup did not force immediate exit")
	}

	// Release hook so the first handler finishes before state is reset
	close(hookBlock)
	<-exitCodes
}

// When the terminal of "sudo bloom" closes, bloom gets one SIGHUP from the
// kernel and one from sudo.
func TestSecondHangupDoesNotForceExit(t *testing.T) {
	t.Run("during exit cleanup", func(t *testing.T) {
		resetSignalState(t)
		defer resetSignalState(t)

		hookStarted := make(chan struct{})
		hookBlock := make(chan struct{})
		SetPreExitHook(func() error {
			close(hookStarted)
			<-hookBlock
			return nil
		})
		exitCodes := make(chan int, 2)
		exitFunc = func(code int) { exitCodes <- code }

		go handleSignal(syscall.SIGHUP)
		<-hookStarted
		handleSignal(syscall.SIGHUP)

		if len(exitCodes) != 0 {
			t.Errorf("bloom exited with %d before the cleanup was complete", <-exitCodes)
		}
		close(hookBlock)
		if code := <-exitCodes; code != 129 {
			t.Errorf("exit code = %d, want 129", code)
		}
	})

	t.Run("during a critical section", func(t *testing.T) {
		resetSignalState(t)
		defer resetSignalState(t)

		var exitCodes []int
		exitFunc = func(code int) { exitCodes = append(exitCodes, code) }

		EnterCriticalSection("test-op")
		handleSignal(syscall.SIGHUP)
		handleSignal(syscall.SIGHUP)

		if len(exitCodes) != 0 {
			t.Errorf("bloom exited with %v in the critical section", exitCodes)
		}
		if !ExitCriticalSection() || len(exitCodes) != 1 || exitCodes[0] != 129 {
			t.Errorf("exit codes after the critical section = %v, want [129]", exitCodes)
		}
	})
}
