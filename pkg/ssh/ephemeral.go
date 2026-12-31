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

package ssh

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/silogen/cluster-bloom/pkg/fileutil"
)

// EphemeralSSHManager manages temporary SSH keys for single-node Ansible deployments
type EphemeralSSHManager struct {
	WorkDir              string // Bloom work directory
	Username             string // Target user (from SUDO_USER/USER)
	PrivateKeyPath       string // {workdir}/ssh/id_ephemeral
	PublicKeyPath        string // {workdir}/ssh/id_ephemeral.pub
	AuthorizedKeysPath   string // /home/{username}/.ssh/authorized_keys
	AuthorizedKeysBackup string // {workdir}/ssh/authorized_keys.backup
	isInstalled          bool   // Track installation state for cleanup
	cleanedUp            bool   // Nothing removes a key that Setup installs after Cleanup

	// Cleanup can be invoked twice in close succession: once from the
	// executor's deferred cleanup on normal return, and once from
	// setupHostSSHSignalHandling's signal handler if a signal lands right as
	// the run finishes. Serialize them so the restore happens exactly once.
	mu sync.Mutex
}

// NewEphemeralSSHManager creates a new ephemeral SSH key manager for single-node deployment
func NewEphemeralSSHManager(workDir, username string) (*EphemeralSSHManager, error) {
	sshDir := filepath.Join(workDir, "ssh")

	// Get the user's actual home directory
	userSSHDir, err := getUserSSHDir(username)
	if err != nil {
		return nil, fmt.Errorf("failed to create SSH manager: %w", err)
	}

	// Generate timestamped backup filename in the same directory as authorized_keys
	timestamp := time.Now().Format("20060102_150405")
	backupFilename := fmt.Sprintf("authorized_keys.backup.%s", timestamp)
	authKeysBackupPath := filepath.Join(userSSHDir, backupFilename)

	return &EphemeralSSHManager{
		WorkDir:              workDir,
		Username:             username,
		PrivateKeyPath:       filepath.Join(sshDir, "id_ephemeral"),
		PublicKeyPath:        filepath.Join(sshDir, "id_ephemeral.pub"),
		AuthorizedKeysPath:   filepath.Join(userSSHDir, "authorized_keys"),
		AuthorizedKeysBackup: authKeysBackupPath,
		isInstalled:          false,
	}, nil
}
func getUserSSHDir(username string) (string, error) {
	// Look up the actual user to get their home directory
	// Don't rely on HOME env var as it may point to /root when using sudo
	userInfo, err := user.Lookup(username)
	if err != nil {
		return "", fmt.Errorf("failed to lookup user %s: %w", username, err)
	}
	return filepath.Join(userInfo.HomeDir, ".ssh"), nil
}

// Setup generates ephemeral SSH keys and installs the public key for localhost access
func (e *EphemeralSSHManager) Setup() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.cleanedUp {
		return errors.New("the run is already stopping")
	}

	// Generate ephemeral key pair
	if err := e.generateKey(); err != nil {
		return fmt.Errorf("failed to generate ephemeral key: %w", err)
	}

	// Install public key to authorized_keys
	if err := e.installPublicKey(); err != nil {
		return fmt.Errorf("failed to install public key: %w", err)
	}

	return nil
}

// Cleanup removes the ephemeral public key and restores original authorized_keys
func (e *EphemeralSSHManager) Cleanup() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cleanedUp = true

	// Remove public key from authorized_keys. Key files are removed below
	// even if this fails, so a failed restore doesn't also leak the keypair.
	restoreErr := e.removePublicKey()

	e.removeKeyFiles() // always returns nil; errors are just printed as warnings

	if restoreErr != nil {
		return fmt.Errorf("failed to remove SSH key for user %s: %w", e.Username, restoreErr)
	}

	return nil
}

// generateKey creates an ED25519 key pair for ephemeral use
func (e *EphemeralSSHManager) generateKey() error {
	// Ensure SSH directory exists
	sshDir := filepath.Dir(e.PrivateKeyPath)
	if err := os.MkdirAll(sshDir, 0700); err != nil {
		return fmt.Errorf("failed to create SSH directory: %w", err)
	}

	// Generate ED25519 key pair
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("failed to generate ED25519 key: %w", err)
	}

	// Convert to PKCS8 format for PEM encoding
	privateKeyBytes, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return fmt.Errorf("failed to marshal private key: %w", err)
	}

	// Create PEM block for private key
	privateKeyPEM := &pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: privateKeyBytes,
	}

	// Write private key file
	privateKeyFile, err := os.OpenFile(e.PrivateKeyPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("failed to create private key file: %w", err)
	}
	defer privateKeyFile.Close()

	if err := pem.Encode(privateKeyFile, privateKeyPEM); err != nil {
		return fmt.Errorf("failed to write private key: %w", err)
	}

	// Generate SSH public key
	publicKey, err := ssh.NewPublicKey(privateKey.Public())
	if err != nil {
		return fmt.Errorf("failed to create SSH public key: %w", err)
	}

	// Format public key for OpenSSH
	publicKeyBytes := ssh.MarshalAuthorizedKey(publicKey)
	publicKeyString := fmt.Sprintf("%s bloom-ephemeral@localhost", strings.TrimSpace(string(publicKeyBytes)))

	// Write public key file
	if err := os.WriteFile(e.PublicKeyPath, []byte(publicKeyString), 0644); err != nil {
		return fmt.Errorf("failed to write public key: %w", err)
	}

	return nil
}

// validateAuthorizedKeys checks that .ssh directory and authorized_keys file exist with correct permissions
func (e *EphemeralSSHManager) validateAuthorizedKeys() error {
	userSSHDir := filepath.Dir(e.AuthorizedKeysPath)

	// Check if .ssh directory exists and has 700 permissions
	sshInfo, err := os.Stat(userSSHDir)
	if os.IsNotExist(err) {
		fmt.Printf("❌ ERROR: SSH directory does not exist: %s\n", userSSHDir)
		fmt.Printf("   Please ensure SSH is properly configured for user %s\n", e.Username)
		return fmt.Errorf("SSH directory missing: %s", userSSHDir)
	}
	if err != nil {
		return fmt.Errorf("failed to check SSH directory: %w", err)
	}

	sshPerms := sshInfo.Mode().Perm()
	if sshPerms != 0700 {
		fmt.Printf("❌ ERROR: SSH directory has incorrect permissions: %o (expected 700)\n", sshPerms)
		fmt.Printf("   Please fix permissions: chmod 700 %s\n", userSSHDir)
		return fmt.Errorf("SSH directory has incorrect permissions: %o", sshPerms)
	}

	// Check if authorized_keys file exists and has 600 permissions
	authKeysInfo, err := os.Stat(e.AuthorizedKeysPath)
	if os.IsNotExist(err) {
		fmt.Printf("❌ ERROR: authorized_keys file does not exist: %s\n", e.AuthorizedKeysPath)
		fmt.Printf("   Please ensure authorized_keys is properly configured for user %s\n", e.Username)
		return fmt.Errorf("authorized_keys file missing: %s", e.AuthorizedKeysPath)
	}
	if err != nil {
		return fmt.Errorf("failed to check authorized_keys file: %w", err)
	}

	authKeysPerms := authKeysInfo.Mode().Perm()
	if authKeysPerms != 0600 {
		fmt.Printf("❌ ERROR: authorized_keys file has incorrect permissions: %o (expected 600)\n", authKeysPerms)
		fmt.Printf("   Please fix permissions: chmod 600 %s\n", e.AuthorizedKeysPath)
		return fmt.Errorf("authorized_keys file has incorrect permissions: %o", authKeysPerms)
	}

	// Check if bloom ephemeral key already exists
	authKeysContent, err := os.ReadFile(e.AuthorizedKeysPath)
	if err != nil {
		return fmt.Errorf("failed to read authorized_keys for validation: %w", err)
	}

	// Check for either bloom marker (comment or hostname)
	hasBloomComment := strings.Contains(string(authKeysContent), "# bloom-ephemeral-key")
	hasBloomHostname := strings.Contains(string(authKeysContent), "bloom-ephemeral@localhost")

	if hasBloomComment || hasBloomHostname {
		fmt.Printf("❌ ERROR: Bloom ephemeral key already exists in authorized_keys\n")
		fmt.Printf("   This indicates a previous bloom run was not cleaned up properly.\n")
		fmt.Printf("   RECOMMENDED: Restore from backup (if available):\n")
		fmt.Printf("   1. Check for backup files: ls %s*.backup.*\n", e.AuthorizedKeysPath)
		fmt.Printf("   2. Restore the most recent backup:\n")
		fmt.Printf("      cp %s.backup.YYYYMMDD_HHMMSS %s\n", e.AuthorizedKeysPath, e.AuthorizedKeysPath)
		fmt.Printf("   3. Re-run bloom\n")
		fmt.Printf("   ALTERNATIVE: Manual removal (if no backup available):\n")
		fmt.Printf("   1. Edit the file: nano %s\n", e.AuthorizedKeysPath)
		fmt.Printf("   2. Look for and remove lines containing:\n")
		fmt.Printf("      - '# bloom-ephemeral-key' (comment marker)\n")
		fmt.Printf("      - 'bloom-ephemeral@localhost' (hostname marker)\n")
		fmt.Printf("   3. The line will look like:\n")
		fmt.Printf("      ssh-ed25519 AAAAC3NzaC... bloom-ephemeral@localhost # bloom-ephemeral-key\n")
		fmt.Printf("   4. Delete the entire line(s) with bloom markers\n")
		fmt.Printf("   5. Save and re-run bloom\n")
		return fmt.Errorf("bloom ephemeral key already exists in authorized_keys")
	}

	return nil
}

// installPublicKey backs up original authorized_keys and adds ephemeral public key
// Process: 1) validate prerequisites, 2) backup, 3) append key and overwrite original in one atomic, owned write
func (e *EphemeralSSHManager) installPublicKey() error {
	return e.runAsUser(func() error {
		// Validate .ssh directory and authorized_keys file exist with correct permissions
		if err := e.validateAuthorizedKeys(); err != nil {
			return err
		}

		// Step 1: Get original file info and read its content once.
		// (we know the file exists because validateAuthorizedKeys() passed)
		originalUID, originalGID, originalMode, err := getFileInfo(e.AuthorizedKeysPath)
		if err != nil {
			return fmt.Errorf("failed to get original file info: %w", err)
		}

		content, err := os.ReadFile(e.AuthorizedKeysPath)
		if err != nil {
			return fmt.Errorf("failed to read authorized_keys: %w", err)
		}

		// Create backup
		if err := fileutil.WriteAtomically(e.AuthorizedKeysBackup, content, originalMode); err != nil {
			return fmt.Errorf("failed to backup authorized_keys: %w", err)
		}

		// Step 2: Append the ephemeral key and write the result straight to
		// authorized_keys, preserving the original owner and mode.
		pubKeyContent, err := os.ReadFile(e.PublicKeyPath)
		if err != nil {
			return fmt.Errorf("failed to read public key: %w", err)
		}

		comment := "# bloom-ephemeral-key"
		keyEntry := fmt.Sprintf("\n%s %s\n", strings.TrimSpace(string(pubKeyContent)), comment)
		newContent := append(append([]byte{}, content...), []byte(keyEntry)...)

		// Set before the write, because the write can fail when the key is already active.
		e.isInstalled = true
		if err := fileutil.WriteAtomicallyOwned(e.AuthorizedKeysPath, newContent, originalMode, originalUID, originalGID); err != nil {
			return fmt.Errorf("failed to overwrite original file: %w", err)
		}
		return nil
	})
}

// removePublicKey restores original authorized_keys from backup
// All operations run in the target user's context for proper file permissions
func (e *EphemeralSSHManager) removePublicKey() error {
	if !e.isInstalled {
		return nil // Nothing to remove
	}

	return e.runAsUser(e.restoreAuthorizedKeysFromBackup)
}

// restoreAuthorizedKeysFromBackup overwrites AuthorizedKeysPath with the
// backed-up content, preserving whatever mode and owner the live file
// currently has. If the live file can't be statted (e.g. it was removed out
// from under us), it falls back to the target user rather than -1,-1: leaving
// ownership unset would publish the freshly-renamed file owned by whoever
// bloom is running as (root, under sudo) for the window before
// runAsUser's later chown fixup runs, and a signal landing in that window
// would leave it that way.
func (e *EphemeralSSHManager) restoreAuthorizedKeysFromBackup() error {
	content, err := os.ReadFile(e.AuthorizedKeysBackup)
	if err != nil {
		return fmt.Errorf("backup %s is missing or unreadable; authorized_keys left untouched: %w", e.AuthorizedKeysBackup, err)
	}

	mode := os.FileMode(0600)
	var uid, gid int
	if fileUID, fileGID, fileMode, statErr := getFileInfo(e.AuthorizedKeysPath); statErr == nil {
		mode, uid, gid = fileMode, fileUID, fileGID
	} else if targetUID, targetGID, userErr := getUserInfo(e.Username); userErr == nil {
		uid, gid = int(targetUID), int(targetGID)
	} else {
		return fmt.Errorf("failed to resolve owner for %s: %w", e.AuthorizedKeysPath, userErr)
	}

	if err := fileutil.WriteAtomicallyOwned(e.AuthorizedKeysPath, content, mode, uid, gid); err != nil {
		return fmt.Errorf("failed to restore %s from backup: %w", e.AuthorizedKeysPath, err)
	}
	e.isInstalled = false

	// Print after the restore, because a write to a full output pipe blocks.
	if len(content) == 0 {
		// Empty backup might be valid (no existing keys), but log it
		fmt.Printf("      ⚠️ Backup file is empty (may be valid if no keys existed)\n")
	}
	return nil
}

// removeKeyFiles deletes the ephemeral key files (preserves backup)
func (e *EphemeralSSHManager) removeKeyFiles() error {
	files := []string{
		e.PrivateKeyPath,
		e.PublicKeyPath,
		// Note: AuthorizedKeysBackup is intentionally preserved
	}

	for _, file := range files {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			fmt.Printf("   Warning: Failed to remove %s: %v\n", file, err)
		}
	}

	// Try to remove SSH directory if empty
	sshDir := filepath.Dir(e.PrivateKeyPath)
	os.Remove(sshDir) // Ignore error - directory might not be empty

	return nil
}

// getUserInfo gets the target user's uid and gid for context switching
func getUserInfo(username string) (uint32, uint32, error) {
	userInfo, err := user.Lookup(username)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to lookup user %s: %w", username, err)
	}

	uid, err := strconv.ParseUint(userInfo.Uid, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid uid for user %s: %w", username, err)
	}

	gid, err := strconv.ParseUint(userInfo.Gid, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid gid for user %s: %w", username, err)
	}

	return uint32(uid), uint32(gid), nil
}

// getFileInfo gets the ownership, permissions, and other info for a file
func getFileInfo(filePath string) (uid int, gid int, mode os.FileMode, err error) {
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		return 0, 0, 0, err
	}

	// Get the underlying system-specific file info
	sys := fileInfo.Sys()
	if sys == nil {
		return 0, 0, fileInfo.Mode(), fmt.Errorf("unable to get system file info")
	}

	// Cast to unix-specific stat structure
	stat, ok := sys.(*syscall.Stat_t)
	if !ok {
		return 0, 0, fileInfo.Mode(), fmt.Errorf("unable to get unix stat info")
	}

	return int(stat.Uid), int(stat.Gid), fileInfo.Mode(), nil
}

// runAsUser executes a function and ensures proper file ownership
// Instead of changing process UID, runs as root and sets correct ownership after operations
// This is more reliable and works around privilege switching limitations
func (e *EphemeralSSHManager) runAsUser(operation func() error) error {
	// Get target user information for ownership setting
	targetUID, targetGID, err := getUserInfo(e.Username)
	if err != nil {
		return fmt.Errorf("failed to get user info for ownership setting: %w", err)
	}

	// Execute the operation as root (current context)
	operationErr := operation()
	if operationErr != nil {
		return operationErr
	}

	// Set correct ownership on SSH files after operation
	if err := e.setSSHFileOwnership(int(targetUID), int(targetGID)); err != nil {
		return fmt.Errorf("failed to set correct ownership on SSH files: %w", err)
	}

	return nil
}

// setSSHFileOwnership ensures SSH directory and files have correct ownership
func (e *EphemeralSSHManager) setSSHFileOwnership(uid, gid int) error {
	// Set ownership on .ssh directory
	userSSHDir := filepath.Dir(e.AuthorizedKeysPath)
	if err := os.Chown(userSSHDir, uid, gid); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to set ownership on SSH directory %s: %w", userSSHDir, err)
	}

	// Set ownership on authorized_keys file if it exists
	if _, err := os.Stat(e.AuthorizedKeysPath); err == nil {
		if err := os.Chown(e.AuthorizedKeysPath, uid, gid); err != nil {
			return fmt.Errorf("failed to set ownership on authorized_keys: %w", err)
		}
	}

	// Set ownership on backup file if it exists
	if _, err := os.Stat(e.AuthorizedKeysBackup); err == nil {
		if err := os.Chown(e.AuthorizedKeysBackup, uid, gid); err != nil {
			return fmt.Errorf("failed to set ownership on backup file: %w", err)
		}
	}

	return nil
}
