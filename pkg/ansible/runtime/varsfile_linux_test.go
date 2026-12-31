//go:build linux

/**
 * Copyright 2025 Advanced Micro Devices, Inc.  All rights reserved.
 *
 *  Licensed under the Apache License, Version 2.0 (the "License");
 *  you may not use this file except in compliance with the License.
 *  You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 *  Unless required by applicable law or agreed to in writing, software
 *  distributed under the License is distributed on an "AS IS" BASIS,
 *  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  See the License for the specific language governing permissions and
 *  limitations under the License.
**/

package runtime

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/silogen/cluster-bloom/pkg/ssh"
)

const originalAuthorizedKeys = "ssh-ed25519 AAAAOriginal operator@example.com\n"

// newRunFixture keeps every path under t.TempDir(), so that a test never
// touches the real ~/.ssh/authorized_keys.
func newRunFixture(t *testing.T) (manager *ssh.EphemeralSSHManager, varsPath string) {
	t.Helper()
	resetSignalState(t)
	t.Cleanup(func() { resetSignalState(t) })

	manager = newRunManager(t, t.TempDir())
	return manager, filepath.Join(filepath.Dir(manager.PrivateKeyPath), varsFileName)
}

func newRunManager(t *testing.T, root string) *ssh.EphemeralSSHManager {
	t.Helper()
	current, err := user.Current()
	if err != nil {
		t.Skipf("cannot determine current user: %v", err)
	}

	homeSSHDir := filepath.Join(root, "home", ".ssh")
	workSSHDir := filepath.Join(root, "work", "ssh")
	if err := os.MkdirAll(homeSSHDir, 0700); err != nil {
		t.Fatal(err)
	}
	manager := &ssh.EphemeralSSHManager{
		WorkDir:              filepath.Join(root, "work"),
		Username:             current.Username,
		PrivateKeyPath:       filepath.Join(workSSHDir, "id_ephemeral"),
		PublicKeyPath:        filepath.Join(workSSHDir, "id_ephemeral.pub"),
		AuthorizedKeysPath:   filepath.Join(homeSSHDir, "authorized_keys"),
		AuthorizedKeysBackup: filepath.Join(homeSSHDir, "authorized_keys.backup.test"),
	}
	if err := os.WriteFile(manager.AuthorizedKeysPath, []byte(originalAuthorizedKeys), 0600); err != nil {
		t.Fatal(err)
	}
	return manager
}

func assertAuthorizedKeysRestored(t *testing.T, manager *ssh.EphemeralSSHManager) {
	t.Helper()
	got, err := os.ReadFile(manager.AuthorizedKeysPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != originalAuthorizedKeys {
		t.Errorf("authorized_keys was not restored, got:\n%s", got)
	}
}

func assertRunFilesGone(t *testing.T, manager *ssh.EphemeralSSHManager) {
	t.Helper()
	if _, err := os.Stat(filepath.Dir(manager.PrivateKeyPath)); !os.IsNotExist(err) {
		t.Errorf("run directory still exists (stat error = %v)", err)
	}
}

func TestVarsFileLivesOnlyDuringTheRun(t *testing.T) {
	for name, wantCode := range map[string]int{"normal exit": 0, "failed run": 3} {
		t.Run(name, func(t *testing.T) {
			manager, varsPath := newRunFixture(t)
			script := fmt.Sprintf("stat -c %%a '%s' && cat '%s'; exit %d", varsPath, varsPath, wantCode)
			cmd := exec.Command("sh", "-c", script)
			var seen bytes.Buffer
			cmd.Stdout = &seen

			code := runWithCleanup(manager, []byte(`{"JOIN_TOKEN":"secret"}`), cmd)

			if code != wantCode {
				t.Errorf("exit code = %d, want %d", code, wantCode)
			}
			if want := "600\n" + `{"JOIN_TOKEN":"secret"}`; seen.String() != want {
				t.Errorf("the child saw %q, want %q", seen.String(), want)
			}
			assertRunFilesGone(t, manager)
			assertAuthorizedKeysRestored(t, manager)
		})
	}
}

func TestChildThatDoesNotStartLeavesNoVarsFile(t *testing.T) {
	manager, _ := newRunFixture(t)

	if code := runWithCleanup(manager, []byte(`{}`), exec.Command("/nonexistent")); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}

	assertRunFilesGone(t, manager)
	assertAuthorizedKeysRestored(t, manager)
}

func TestSignalRemovesVarsFileAndRestoresAuthorizedKeys(t *testing.T) {
	manager, varsPath := newRunFixture(t)
	release := filepath.Join(t.TempDir(), "release")
	cmd := exec.Command("sh", "-c", fmt.Sprintf("while [ ! -e '%s' ]; do sleep 0.05; done", release))
	exitCode := 0
	exitFunc = func(code int) { exitCode = code }

	done := make(chan struct{})
	go func() {
		defer close(done)
		runWithCleanup(manager, []byte(`{"JOIN_TOKEN":"secret"}`), cmd)
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(varsPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the variables file was not written")
		}
	}

	handleSignal(os.Interrupt)

	// The child still runs here, so only the signal hook can have cleaned up.
	assertRunFilesGone(t, manager)
	assertAuthorizedKeysRestored(t, manager)
	if exitCode != 130 {
		t.Errorf("exit code = %d, want 130", exitCode)
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	<-done
}

func TestRunKeepsAnExistingFileOfTheOperator(t *testing.T) {
	for name, test := range map[string]struct {
		file     string
		wantCode int
	}{
		"other name": {"ansible-vars.json", 0},
		"same name":  {varsFileName, 1},
	} {
		t.Run(name, func(t *testing.T) {
			manager, varsPath := newRunFixture(t)
			existing := filepath.Join(filepath.Dir(varsPath), test.file)
			if err := os.MkdirAll(filepath.Dir(existing), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(existing, []byte("operator data"), 0644); err != nil {
				t.Fatal(err)
			}

			if code := runWithCleanup(manager, []byte(`{}`), exec.Command("true")); code != test.wantCode {
				t.Errorf("exit code = %d, want %d", code, test.wantCode)
			}

			if content, err := os.ReadFile(existing); string(content) != "operator data" {
				t.Errorf("content = %q (%v), want the file unchanged", content, err)
			}
			files, _ := os.ReadDir(filepath.Dir(existing))
			if len(files) != 1 {
				t.Errorf("the run directory has %v, want only %s", files, test.file)
			}
			assertAuthorizedKeysRestored(t, manager)
		})
	}
}

func TestVarsFileIsNotWrittenAfterCleanup(t *testing.T) {
	path := filepath.Join(t.TempDir(), varsFileName)
	vars := &varsFile{path: path}

	vars.remove()

	if err := vars.write([]byte(`{}`)); err == nil {
		t.Error("write() after remove() = nil, want an error")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the variables file exists after cleanup (stat error = %v)", err)
	}
}

func TestVarsFileRemovalFailureStillRestoresAuthorizedKeys(t *testing.T) {
	manager, varsPath := newRunFixture(t)
	// A directory that is not empty makes os.Remove fail.
	cmd := exec.Command("sh", "-c", fmt.Sprintf("rm '%s' && mkdir -p '%s/x'", varsPath, varsPath))

	if code := runWithCleanup(manager, []byte(`{}`), cmd); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}

	if _, err := os.Stat(varsPath); err != nil {
		t.Fatalf("the test did not make the removal fail: %v", err)
	}
	assertAuthorizedKeysRestored(t, manager)
	if _, err := os.Stat(manager.PrivateKeyPath); !os.IsNotExist(err) {
		t.Errorf("the ephemeral private key still exists (stat error = %v)", err)
	}
}

func TestBlockedVarsFileDoesNotDelayTheRestore(t *testing.T) {
	manager, varsPath := newRunFixture(t)
	if err := manager.Setup(); err != nil {
		t.Fatal(err)
	}
	vars := &varsFile{path: varsPath}
	if err := vars.write([]byte(`{"JOIN_TOKEN":"secret"}`)); err != nil {
		t.Fatal(err)
	}
	SetPreExitHook(func() error { return cleanUpRun(manager, vars) })
	exitCodes := make(chan int, 2)
	exitFunc = func(code int) { exitCodes <- code }
	signals := make(chan os.Signal)
	defer close(signals)
	go dispatchSignals(signals)

	// A write that hangs on the work directory holds this lock.
	vars.mu.Lock()
	signals <- os.Interrupt
	waitFor(t, "the restore of authorized_keys", func() bool {
		content, err := os.ReadFile(manager.AuthorizedKeysPath)
		return err == nil && string(content) == originalAuthorizedKeys
	})

	signals <- os.Interrupt
	if code := <-exitCodes; code != 130 {
		t.Errorf("forced exit code = %d, want 130", code)
	}
	// A forced exit can leave this file behind, but not a usable key.
	if _, err := os.Stat(varsPath); err != nil {
		t.Errorf("the test did not block the removal: %v", err)
	}
	assertAuthorizedKeysRestored(t, manager)

	vars.mu.Unlock()
	<-exitCodes
	assertRunFilesGone(t, manager)
}

func TestOpenLogFileNarrowsAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bloom.log")
	if err := os.WriteFile(path, []byte("old\n"), 0644); err != nil {
		t.Fatal(err)
	}

	log, err := openLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	log.WriteString("new\n")

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("mode = %o, want 600", info.Mode().Perm())
	}
	if content, _ := os.ReadFile(path); !strings.HasPrefix(string(content), "old\nnew") {
		t.Errorf("content = %q, want the old text kept", content)
	}
}

// TestBloomProcess is not a test. startBloom runs it in a separate process, so
// that a test can send real signals to the real handler.
func TestBloomProcess(t *testing.T) {
	root := os.Getenv("BLOOM_TEST_ROOT")
	if root == "" {
		t.Skip("only for startBloom")
	}
	manager := newRunManager(t, root)
	ready := filepath.Join(root, "ready")
	os.Exit(runWithCleanup(manager, []byte(`{"JOIN_TOKEN":"secret"}`), exec.Command("sh", "-c", "touch '"+ready+"'; exec sleep 60")))
}

// startBloom returns the process and the paths that it uses under root. The
// process creates the file root/ready when its child command runs.
func startBloom(t *testing.T, root string, output *os.File) (cmd *exec.Cmd, manager *ssh.EphemeralSSHManager) {
	t.Helper()
	cmd = exec.Command(os.Args[0], "-test.run=^TestBloomProcess$")
	cmd.Env = append(os.Environ(), "BLOOM_TEST_ROOT="+root)
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	return cmd, &ssh.EphemeralSSHManager{
		PrivateKeyPath:     filepath.Join(root, "work", "ssh", "id_ephemeral"),
		PublicKeyPath:      filepath.Join(root, "work", "ssh", "id_ephemeral.pub"),
		AuthorizedKeysPath: filepath.Join(root, "home", ".ssh", "authorized_keys"),
	}
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !condition(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Errorf("timeout while waiting for %s", what)
			return
		}
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	waitFor(t, path, func() bool {
		_, err := os.Stat(path)
		return err == nil
	})
}

func TestInterruptCleansUpWithoutAnOutputReader(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	bloom, manager := startBloom(t, root, writer)
	waitForFile(t, filepath.Join(root, "ready"))
	writer.Close()
	reader.Close()

	bloom.Process.Signal(os.Interrupt)
	bloom.Wait()

	if code := bloom.ProcessState.ExitCode(); code != 130 {
		t.Errorf("bloom ended with %v, want exit code 130", bloom.ProcessState)
	}
	assertRunFilesGone(t, manager)
	assertAuthorizedKeysRestored(t, manager)
}

// A pager that waits for the operator does not read the pipe, so each write to
// a full pipe blocks.
func TestInterruptCleansUpWhileOutputIsBlocked(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	fd := int(writer.Fd())
	syscall.SetNonblock(fd, true)
	for err = nil; err == nil; {
		_, err = syscall.Write(fd, make([]byte, 4096))
	}
	syscall.SetNonblock(fd, false)
	root := t.TempDir()
	bloom, manager := startBloom(t, root, writer)
	waitForFile(t, filepath.Join(root, "ready"))
	writer.Close()

	bloom.Process.Signal(os.Interrupt)

	waitFor(t, "the cleanup", func() bool {
		_, err := os.Stat(filepath.Dir(manager.PrivateKeyPath))
		return os.IsNotExist(err)
	})
	assertAuthorizedKeysRestored(t, manager)
}

func TestInterruptDuringKeySetupCleansUp(t *testing.T) {
	root := t.TempDir()
	publicKey := filepath.Join(root, "work", "ssh", "id_ephemeral.pub")
	if err := os.MkdirAll(filepath.Dir(publicKey), 0700); err != nil {
		t.Fatal(err)
	}
	// The setup stops at the FIFO until this test passes the key on.
	if err := syscall.Mkfifo(publicKey, 0600); err != nil {
		t.Fatal(err)
	}
	bloom, manager := startBloom(t, root, nil)
	waitForFile(t, manager.PrivateKeyPath)

	bloom.Process.Signal(os.Interrupt)
	go func() {
		key, _ := os.ReadFile(publicKey)
		os.WriteFile(publicKey, key, 0600)
	}()
	bloom.Wait()

	assertRunFilesGone(t, manager)
	assertAuthorizedKeysRestored(t, manager)
}

// The setup installs the key and then sets the owner of the files, which only
// root can do for another user.
func TestFailedKeySetupRestoresAuthorizedKeys(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can set each owner")
	}
	manager, _ := newRunFixture(t)
	manager.Username = "root"

	if code := runWithCleanup(manager, []byte(`{}`), exec.Command("true")); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}

	assertRunFilesGone(t, manager)
	assertAuthorizedKeysRestored(t, manager)
}
