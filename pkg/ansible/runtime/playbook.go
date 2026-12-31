package runtime

import (
	"crypto/rand"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

//go:embed playbooks
var embeddedPlaybooks embed.FS

// varsFileName is the variables file of this process. The random part keeps it
// apart from the files of the operator and of other runs. The file is in the
// ssh/ run directory, which the runtime container mounts at /root/.ssh.
var varsFileName = "ansible-vars-" + rand.Text() + ".json"

func getWorkDir() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get current directory: %w", err)
	}
	return filepath.Join(cwd, ".bloom"), nil
}

func backupLogFile(workDir string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get current directory: %w", err)
	}

	logPath := filepath.Join(cwd, "bloom.log")

	if _, err := os.Stat(logPath); os.IsNotExist(err) {
		return nil
	}

	timestamp := time.Now().Format("20060102-150405")
	backupPath := filepath.Join(cwd, fmt.Sprintf("bloom-%s.log", timestamp))

	if err := os.Rename(logPath, backupPath); err != nil {
		return fmt.Errorf("failed to backup bloom.log: %w", err)
	}

	fmt.Printf("Backed up bloom.log to %s\n", filepath.Base(backupPath))
	return nil
}

func RunPlaybook(config map[string]any, playbookName string, dryRun bool, tags string, outputMode OutputMode, version string) (int, error) {
	workDir, err := getWorkDir()
	if err != nil {
		return 1, err
	}

	playbookDir := filepath.Join(workDir, "playbooks")

	os.RemoveAll(playbookDir)
	if err := extractEmbeddedPlaybooks(playbookDir); err != nil {
		return 1, fmt.Errorf("extract playbooks: %w", err)
	}

	if err := ExtractManifests(playbookDir); err != nil {
		return 1, fmt.Errorf("extract manifests: %w", err)
	}

	playbookPath := filepath.Join(playbookDir, playbookName)

	return RunPlaybookDirect(playbookPath, dryRun, tags, config, nil, outputMode, version)
}

func extractEmbeddedPlaybooks(destDir string) error {
	return fs.WalkDir(embeddedPlaybooks, "playbooks", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		relPath, _ := filepath.Rel("playbooks", path)
		if relPath == "." {
			return os.MkdirAll(destDir, 0755)
		}

		destPath := filepath.Join(destDir, relPath)

		if d.IsDir() {
			return os.MkdirAll(destPath, 0755)
		}

		content, err := embeddedPlaybooks.ReadFile(path)
		if err != nil {
			return err
		}

		return os.WriteFile(destPath, content, 0644)
	})
}

// RunPlaybookDirect runs a playbook with the variables in config. extraVars are
// -e values of the operator. They override config, but not the values that
// describe the run. They stay arguments of ansible-playbook, so do not put
// values from a configuration file there.
func RunPlaybookDirect(playbookPath string, dryRun bool, tags string, config map[string]any, extraVars []string, outputMode OutputMode, version string) (int, error) {
	absPath, err := filepath.Abs(playbookPath)
	if err != nil {
		return 1, fmt.Errorf("resolve playbook path: %w", err)
	}

	if _, err := os.Stat(absPath); os.IsNotExist(err) {
		return 1, fmt.Errorf("playbook not found: %s", absPath)
	}

	playbookDir := filepath.Dir(absPath)
	playbookName := filepath.Base(absPath)

	workDir, err := getWorkDir()
	if err != nil {
		return 1, err
	}

	cwd, err := os.Getwd()
	if err != nil {
		return 1, fmt.Errorf("get current directory: %w", err)
	}
	varsJSON, extraArgs, err := ansibleVars(config, extraVars, cwd, version)
	if err != nil {
		return 1, err
	}

	if err := backupLogFile(workDir); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: %v\n", err)
	}

	rootfs := filepath.Join(workDir, "rootfs")

	if !ImageCached(rootfs) {
		if _, err := os.Stat(rootfs); err == nil {
			fmt.Println("Replacing cached Ansible runtime image...")
		} else {
			fmt.Println("Downloading Ansible runtime image (this may take a few minutes)...")
		}
		if err := DiscardRootfs(rootfs); err != nil {
			return 1, err
		}
		if err := os.MkdirAll(rootfs, 0755); err != nil {
			return 1, fmt.Errorf("create rootfs dir: %w", err)
		}
		if err := PullAndExtractImage(ImageRef, rootfs, true); err != nil {
			_ = DiscardRootfs(rootfs)
			return 1, fmt.Errorf("pull image: %w", err)
		}
		if err := MarkImageCached(rootfs); err != nil {
			_ = DiscardRootfs(rootfs)
			return 1, err
		}
		fmt.Println("Image ready.")
	} else {
		fmt.Println("Using cached Ansible runtime image.")
	}

	exitCode := RunContainer(rootfs, playbookDir, playbookName, varsJSON, extraArgs, dryRun, tags, outputMode)
	return exitCode, nil
}

// ExtractEmbeddedPlaybooksToDir extracts embedded playbooks to the specified directory
func ExtractEmbeddedPlaybooksToDir(destDir string) error {
	return extractEmbeddedPlaybooks(destDir)
}

// ansibleVars encodes the variables of a run as one JSON file, and returns it
// with the ansible-playbook arguments that load it. The process list shows
// arguments to every user, so config values go only into the file.
func ansibleVars(config map[string]any, extraVars []string, bloomDir, version string) (varsJSON []byte, args []string, err error) {
	varsJSON, err = json.Marshal(config)
	if err != nil {
		return nil, nil, fmt.Errorf("encode ansible vars: %w", err)
	}

	args = []string{"-e", "@/root/.ssh/" + varsFileName}
	for _, v := range extraVars {
		args = append(args, "-e", v)
	}

	// These values come last, so that extraVars cannot change them. Bloom offers
	// a reboot only if the playbook reports the same run ID.
	runVars := map[string]any{"BLOOM_DIR": bloomDir, "BLOOM_VERSION": version}
	if runID, ok := config["bloom_run_id"]; ok {
		runVars["bloom_run_id"] = runID
	}
	runJSON, err := json.Marshal(runVars)
	if err != nil {
		return nil, nil, fmt.Errorf("encode ansible vars of the run: %w", err)
	}
	args = append(args, "-e", string(runJSON))
	return varsJSON, args, nil
}
