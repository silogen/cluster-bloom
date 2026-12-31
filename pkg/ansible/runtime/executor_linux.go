//go:build linux

package runtime

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/silogen/cluster-bloom/pkg/ssh"
	"golang.org/x/sys/unix"
)

func RunContainer(rootfs, playbookDir, playbook string, varsJSON []byte, extraArgs []string, dryRun bool, tags string, outputMode OutputMode) int {
	// Detect the actual user (not root if using sudo)
	actualUser := os.Getenv("SUDO_USER")
	if actualUser == "" {
		actualUser = os.Getenv("USER")
	}
	if actualUser == "" {
		actualUser = "ubuntu"
	}

	// Get current working directory to pass to child for log file
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to get working directory: %v\n", err)
		cwd = ""
	}

	// Ephemeral SSH key on HOST. runWithCleanup installs it before the container starts
	fmt.Printf("🔑 Setting up ephemeral SSH key...\n")
	sshManager, err := ssh.NewEphemeralSSHManager(cwd, actualUser)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create SSH manager: %v\n", err)
		return 1
	}

	childArgs := []string{"__child__", rootfs, playbookDir, playbook, actualUser, cwd, string(outputMode)}
	if dryRun {
		childArgs = append(childArgs, "--dry-run")
	}
	if tags != "" {
		childArgs = append(childArgs, "--tags", tags)
	}
	childArgs = append(childArgs, extraArgs...)

	cmd := exec.Command("/proc/self/exe", childArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()

	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:   syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS,
		Unshareflags: syscall.CLONE_NEWNS,
	}

	return runWithCleanup(sshManager, varsJSON, cmd)
}

// runWithCleanup installs the ephemeral key and runs cmd with the variables file
// in place. It removes both on every exit path, signals included.
func runWithCleanup(sshManager *ssh.EphemeralSSHManager, varsJSON []byte, cmd *exec.Cmd) int {
	vars := &varsFile{path: filepath.Join(filepath.Dir(sshManager.PrivateKeyPath), varsFileName)}

	// Register pre-exit hook so SSH cleanup happens before signal termination.
	// Must be registered before InitSignalHandling so a signal arriving during
	// the window between the two calls cannot fire a nil hook.
	SetPreExitHook(func() error {
		if err := cleanUpRun(sshManager, vars); err != nil {
			fmt.Fprintf(os.Stderr, "🔥 CRITICAL: Host SSH cleanup failed: %v\n", err)
			return err
		}
		fmt.Printf("✅ Host SSH cleanup completed successfully - original authorized_keys restored!\n")
		return nil
	})

	// Initialize global signal handling for graceful shutdown
	InitSignalHandling()

	// Ensure SSH cleanup happens when function exits
	defer func() {
		if err := cleanUpRun(sshManager, vars); err != nil {
			fmt.Fprintf(os.Stderr, "Error during host SSH cleanup: %v\n", err)
			// Don't exit with error on cleanup failure during defer
		} else {
			fmt.Printf("✅ Host SSH cleanup completed successfully - original authorized_keys restored!\n")
		}
	}()

	if err := sshManager.Setup(); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to setup ephemeral SSH on host: %v\n", err)
		return 1
	}

	if err := vars.write(varsJSON); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to write the Ansible variables file: %v\n", err)
		return 1
	}

	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "Container error: %v\n", err)
		return 1
	}
	return 0
}

// cleanUpRun restores authorized_keys first, because that must not wait for a
// work directory that does not respond. A forced exit during this function can
// leave the private key and the variables file behind.
func cleanUpRun(sshManager *ssh.EphemeralSSHManager, vars *varsFile) error {
	err := sshManager.Cleanup()
	vars.remove()
	os.Remove(filepath.Dir(vars.path)) // Fails if the directory is not empty
	return err
}

func RunChild() {
	rootfs := os.Args[2]
	playbookDir := os.Args[3]
	playbook := os.Args[4]
	username := os.Args[5]
	workDir := os.Args[6]
	outputMode := OutputMode(os.Args[7])

	// Check if --dry-run and --tags flags are present
	dryRun := false
	tags := ""
	extraArgs := []string{}
	for i := 8; i < len(os.Args); i++ {
		if os.Args[i] == "--dry-run" {
			dryRun = true
		} else if os.Args[i] == "--tags" && i+1 < len(os.Args) {
			tags = os.Args[i+1]
			i++ // Skip next arg
		} else {
			extraArgs = append(extraArgs, os.Args[i])
		}
	}

	syscall.Sethostname([]byte("bloom"))

	containerPlaybooks := filepath.Join(rootfs, "playbooks")
	os.MkdirAll(containerPlaybooks, 0755)
	if err := syscall.Mount(playbookDir, containerPlaybooks, "", syscall.MS_BIND, ""); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to mount playbooks: %v\n", err)
		os.Exit(1)
	}

	hostMount := filepath.Join(rootfs, "host")
	os.MkdirAll(hostMount, 0755)
	if err := syscall.Mount("/", hostMount, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to mount host: %v\n", err)
		os.Exit(1)
	}

	// Note: SSH key setup and cleanup is now handled on the host, not in container
	// The ephemeral SSH keys should already be available via bind mount

	// Mount ephemeral SSH directory for container
	ephemeralSSHDir := filepath.Join(workDir, "ssh")
	containerSSHDir := filepath.Join(rootfs, "root", ".ssh")

	// Verify ephemeral SSH directory exists
	if _, err := os.Stat(ephemeralSSHDir); os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "Ephemeral SSH directory does not exist: %s\n", ephemeralSSHDir)
		os.Exit(1)
	}

	// Verify private key exists
	privKeyPath := filepath.Join(ephemeralSSHDir, "id_ephemeral")
	if _, err := os.Stat(privKeyPath); os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "Ephemeral private key does not exist: %s\n", privKeyPath)
		os.Exit(1)
	}

	os.MkdirAll(containerSSHDir, 0700)
	if err := syscall.Mount(ephemeralSSHDir, containerSSHDir, "", syscall.MS_BIND, ""); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to mount ephemeral SSH directory: %v\n", err)
		os.Exit(1)
	}

	if err := pivotRoot(rootfs); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to pivot root: %v\n", err)
		os.Exit(1)
	}

	os.MkdirAll("/proc", 0755)
	syscall.Mount("proc", "/proc", "proc", 0, "")

	os.MkdirAll("/sys", 0755)
	syscall.Mount("sysfs", "/sys", "sysfs", 0, "")

	os.MkdirAll("/dev", 0755)
	syscall.Mount("tmpfs", "/dev", "tmpfs", syscall.MS_NOSUID|syscall.MS_STRICTATIME, "mode=755")

	os.MkdirAll("/dev/pts", 0755)
	syscall.Mount("devpts", "/dev/pts", "devpts", 0, "")

	os.MkdirAll("/dev/shm", 1777)
	syscall.Mount("tmpfs", "/dev/shm", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777")

	os.MkdirAll("/tmp", 1777)
	syscall.Mount("tmpfs", "/tmp", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777")

	unix.Mknod("/dev/null", syscall.S_IFCHR|0666, int(unix.Mkdev(1, 3)))
	unix.Mknod("/dev/zero", syscall.S_IFCHR|0666, int(unix.Mkdev(1, 5)))
	unix.Mknod("/dev/random", syscall.S_IFCHR|0666, int(unix.Mkdev(1, 8)))
	unix.Mknod("/dev/urandom", syscall.S_IFCHR|0666, int(unix.Mkdev(1, 9)))
	unix.Mknod("/dev/tty", syscall.S_IFCHR|0666, int(unix.Mkdev(5, 0)))

	if resolvConf, err := os.ReadFile("/host/run/systemd/resolve/resolv.conf"); err == nil {
		os.WriteFile("/etc/resolv.conf", resolvConf, 0644)
	} else if resolvConf, err := os.ReadFile("/host/etc/resolv.conf"); err == nil {
		os.WriteFile("/etc/resolv.conf", resolvConf, 0644)
	}

	ansibleArgs := []string{
		"--connection=ssh",
		"--inventory=127.0.0.1,",
		"--user=" + username,
		"--become",
		"--ssh-extra-args=-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o IdentitiesOnly=yes -i /root/.ssh/id_ephemeral",
		"-v",
	}
	if tags != "" {
		ansibleArgs = append(ansibleArgs, "--tags", tags)
	}
	ansibleArgs = append(ansibleArgs, filepath.Join("/playbooks", playbook))
	if dryRun {
		ansibleArgs = append(ansibleArgs, "--check")
	}
	ansibleArgs = append(ansibleArgs, extraArgs...)

	// Open log file on host (via /host mount)
	var logFile *os.File
	if workDir != "" {
		logPath := "/host" + workDir + "/bloom.log"
		var err error
		logFile, err = openLogFile(logPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to open bloom.log at %s: %v\n", logPath, err)
			logFile = nil
		}
	}
	defer func() {
		if logFile != nil {
			logFile.Close()
		}
	}()

	// Create output processor
	processor := NewOutputProcessor(outputMode, logFile)

	cmd := exec.Command(ansiblePlaybookPath(), ansibleArgs...)
	cmd.Stdin = os.Stdin

	// Must be set before Start; exec reads Env at Start time. Pinning the
	// interpreter matters because ansible-core 2.21 auto-discovers python3.13
	// where it exists, and python-apt is only built for the system 3.12 —
	// modules then die on import and return a traceback instead of JSON.
	cmd.Env = []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"USER=" + username,
		"ANSIBLE_LOCALHOST_WARNING=False",
		"ANSIBLE_PYTHON_INTERPRETER=/usr/bin/python3",
	}

	// Use pipes to capture and process output
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create stdout pipe: %v\n", err)
		os.Exit(1)
	}

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create stderr pipe: %v\n", err)
		os.Exit(1)
	}

	// Start the command
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to start cluster deployment: %v\n", err)
		os.Exit(1)
	}

	// Process output streams
	go processor.ProcessStream(stdoutPipe, os.Stdout)
	go processor.ProcessStream(stderrPipe, os.Stderr)

	// Wait for command to complete
	if err := cmd.Wait(); err != nil {
		// Print summary before exiting (if clean mode)
		processor.PrintSummary()

		if exitErr, ok := err.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}
		os.Exit(1)
	}

	// Print summary on success (if clean mode)
	processor.PrintSummary()
}

// openLogFile opens the log for the owner only. The mode argument of OpenFile
// applies only to a new file, so an existing file needs the Chmod.
func openLogFile(path string) (*os.File, error) {
	logFile, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	if err := logFile.Chmod(0600); err != nil {
		logFile.Close()
		return nil, err
	}
	return logFile, nil
}

func pivotRoot(newRoot string) error {
	if err := syscall.Mount(newRoot, newRoot, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("bind mount newRoot: %w", err)
	}

	putOld := filepath.Join(newRoot, ".pivot_old")
	if err := os.MkdirAll(putOld, 0700); err != nil {
		return fmt.Errorf("mkdir pivot_old: %w", err)
	}

	if err := syscall.PivotRoot(newRoot, putOld); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}

	if err := os.Chdir("/"); err != nil {
		return fmt.Errorf("chdir: %w", err)
	}

	putOld = "/.pivot_old"
	if err := syscall.Unmount(putOld, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("unmount pivot_old: %w", err)
	}

	return os.RemoveAll(putOld)
}
