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

	current, err := user.Current()
	if err != nil {
		t.Skipf("cannot determine current user: %v", err)
	}

	root := t.TempDir()
	homeSSHDir := filepath.Join(root, "home", ".ssh")
	workSSHDir := filepath.Join(root, "work", "ssh")
	if err := os.MkdirAll(homeSSHDir, 0700); err != nil {
		t.Fatal(err)
	}
	manager = &ssh.EphemeralSSHManager{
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
	if err := manager.Setup(); err != nil {
		t.Fatalf("Setup() = %v", err)
	}
	return manager, filepath.Join(workSSHDir, varsFileName)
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
