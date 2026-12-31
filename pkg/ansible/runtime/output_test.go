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
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func processClean(t *testing.T, input string) (*OutputProcessor, string) {
	t.Helper()
	p := NewOutputProcessor(OutputClean, nil, nil)
	var out bytes.Buffer
	if err := p.ProcessStream(strings.NewReader(input), &out); err != nil {
		t.Fatalf("ProcessStream: %v", err)
	}
	return p, out.String()
}

// Real output of ansible-playbook -v, with shortened results.
const ansibleOutput = `PLAY [localhost] ***************************************************************

TASK [create config] ***********************************************************
changed: [localhost] => {"changed": true, "dest": "/tmp/config.yaml", "mode": "0644", "state": "file"}

TASK [add block] ***************************************************************
changed: [localhost] => {"changed": true, "msg": "Block inserted"}

TASK [ignored failure] *********************************************************
[ERROR]: Task failed: Module failed: The command exited with a non-zero return code.
Origin: /tmp/pb.yaml:11:7

11     - name: ignored failure
         ^ column 7

fatal: [localhost]: FAILED! => {"changed": true, "cmd": ["/bin/false"], "msg": "The command exited with a non-zero return code.", "rc": 1, "stderr": "", "stdout": ""}
...ignoring

TASK [loop later failure] ******************************************************
changed: [localhost] => (item=/bin/true) => {"ansible_loop_var": "item", "changed": true, "cmd": ["/bin/true"], "item": "/bin/true", "msg": "", "rc": 0}
[ERROR]: Task failed: Module failed: The command exited with a non-zero return code.
failed: [localhost] (item=/bin/false) => {"ansible_loop_var": "item", "changed": true, "cmd": ["/bin/false"], "item": "/bin/false", "msg": "The command exited with a non-zero return code.", "rc": 1}

PLAY RECAP *********************************************************************
localhost                  : ok=3    changed=3    unreachable=0    failed=1    skipped=0    rescued=0    ignored=1   
`

func TestProcessStreamReportsRealAnsibleOutput(t *testing.T) {
	p, out := processClean(t, ansibleOutput)

	const erase = "\033[2K\r"
	want := "⏳ create config" + erase + "🔄 (changed) create config (configuration updated)\n" +
		"⏳ add block" + erase + "🔄 (changed) add block (Block inserted)\n" +
		"⏳ ignored failure" + erase + "🙈 (ignored) ignored failure (The command exited with a non-zero return code.)\n" +
		"⏳ loop later failure" + erase + "❌ (failed) loop later failure (The command exited with a non-zero return code.)\n"
	if out != want {
		t.Errorf("output:\n got %q\nwant %q", out, want)
	}
	if want := (PlaybookStats{Changed: 2, Failed: 1, Ignored: 1}); *p.stats != want {
		t.Errorf("stats = %+v, want %+v", *p.stats, want)
	}
}

func TestProcessStreamKeepsWorstResultOfTask(t *testing.T) {
	const (
		ok          = "ok: [h] => (item=a) => {\"changed\": false}\n"
		changed     = "changed: [h] => (item=b) => {\"changed\": true}\n"
		skipped     = "skipping: [h] => (item=c) => {\"changed\": false}\n"
		failed      = "failed: [h] (item=d) => {\"msg\": \"boom\"}\n"
		fatal       = "fatal: [h]: FAILED! => {\"msg\": \"boom\"}\n"
		unreachable = "fatal: [h]: UNREACHABLE! => {\"changed\": false, \"msg\": \"no route\", \"unreachable\": true}\n"
		ignoring    = "...ignoring\n"
	)
	tests := []struct {
		name  string
		lines string
		want  PlaybookStats
	}{
		{"ok after skipped", skipped + ok, PlaybookStats{OK: 1}},
		{"skipped after ok", ok + skipped, PlaybookStats{OK: 1}},
		{"all skipped", skipped + skipped + "skipping: [h]\n", PlaybookStats{Skipped: 1}},
		{"changed after ok", ok + changed, PlaybookStats{Changed: 1}},
		{"ok after changed", changed + ok, PlaybookStats{Changed: 1}},
		{"failed before changed", failed + changed, PlaybookStats{Failed: 1}},
		{"failed after ok", ok + failed, PlaybookStats{Failed: 1}},
		{"fatal", fatal, PlaybookStats{Failed: 1}},
		{"ignored fatal", fatal + ignoring, PlaybookStats{Ignored: 1}},
		{"ignored loop failure", ok + failed + changed + ignoring, PlaybookStats{Ignored: 1}},
		{"failure message that names ignoring", "fatal: [h]: FAILED! => {\"msg\": \"bad line ...ignoring\"}\n", PlaybookStats{Failed: 1}},
		{"unreachable", unreachable, PlaybookStats{Unreachable: 1}},
		{"unreachable after failed", failed + unreachable, PlaybookStats{Unreachable: 1}},
		{"failed after unreachable", unreachable + failed, PlaybookStats{Unreachable: 1}},
		{"ignored unreachable", unreachable + ignoring, PlaybookStats{Ignored: 1}},
		{"included", "included: /playbooks/tasks/a.yaml for h\n", PlaybookStats{}},
		{"no result", "", PlaybookStats{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, _ := processClean(t, "TASK [a] ***\n"+tt.lines)
			if *p.stats != tt.want {
				t.Errorf("stats = %+v, want %+v", *p.stats, tt.want)
			}
		})
	}
}

func TestProcessStreamCountsHandlerSeparately(t *testing.T) {
	p, out := processClean(t, "TASK [a] ***\nok: [h]\n\nRUNNING HANDLER [restart] ***\nfatal: [h]: FAILED! => {\"msg\": \"boom\"}\n")

	if want := (PlaybookStats{OK: 1, Failed: 1}); *p.stats != want {
		t.Errorf("stats = %+v, want %+v", *p.stats, want)
	}
	if !strings.Contains(out, "✅ (ok) a\n") || !strings.Contains(out, "❌ (failed) restart (boom)\n") {
		t.Errorf("unexpected output %q", out)
	}
}

func TestProcessStreamHandlesLongAndUnterminatedLines(t *testing.T) {
	p, out := processClean(t, "TASK [a] ***\nok: [h] => "+strings.Repeat("x", 70000)+
		"\nTASK [b] ***\nfatal: [h]: FAILED! => {\"msg\": \"boom\"}")

	if want := (PlaybookStats{OK: 1, Failed: 1}); *p.stats != want {
		t.Errorf("stats = %+v, want %+v", *p.stats, want)
	}
	if !strings.HasSuffix(out, "❌ (failed) b (boom)\n") {
		t.Errorf("last failure is not in the output: %q", out)
	}
}

// The user must see the running task before its result arrives.
func TestProcessStreamShowsRunningTask(t *testing.T) {
	input, inputWriter := io.Pipe()
	output, outputWriter := io.Pipe()
	p := NewOutputProcessor(OutputClean, nil, nil)
	go p.ProcessStream(input, outputWriter)

	io.WriteString(inputWriter, "TASK [slow] ***\n")
	want := "⏳ slow"
	got := make([]byte, len(want))
	if _, err := io.ReadFull(output, got); err != nil || string(got) != want {
		t.Fatalf("got %q, %v, want %q", got, err, want)
	}
	go io.Copy(io.Discard, output)
	inputWriter.Close()
}

func TestProcessStreamVerboseAndLogKeepAllLines(t *testing.T) {
	log, err := os.CreateTemp(t.TempDir(), "log")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	p := NewOutputProcessor(OutputVerbose, log, nil)
	input := "TASK [a] ***\nok: [h] => " + strings.Repeat("x", 70000) + "\nlast"
	var out bytes.Buffer
	if err := p.ProcessStream(strings.NewReader(input), &out); err != nil {
		t.Fatalf("ProcessStream: %v", err)
	}
	logged, err := os.ReadFile(log.Name())
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != input+"\n" || string(logged) != input+"\n" {
		t.Errorf("lines lost: output has %d bytes, log has %d, want %d", out.Len(), len(logged), len(input)+1)
	}
}

func TestProcessStreamReturnsReadErrorAndLastResult(t *testing.T) {
	boom := errors.New("boom")
	p := NewOutputProcessor(OutputClean, nil, nil)
	input := io.MultiReader(strings.NewReader("TASK [a] ***\nfatal: [h]: FAILED! => {}\n"), iotest.ErrReader(boom))
	if err := p.ProcessStream(input, io.Discard); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
	if p.stats.Failed != 1 {
		t.Errorf("stats = %+v, want one failed task", *p.stats)
	}
}

func TestRunCommandProcessesBothStreamsAndReturnsExitCode(t *testing.T) {
	p := NewOutputProcessor(OutputClean, nil, nil)
	script := `i=0; while [ $i -lt 500 ]; do echo "TASK [a] ***"; echo "[WARNING]: w" >&2; echo "ok: [h]"; i=$((i+1)); done
echo "TASK [b] ***" >&2; echo 'fatal: [h]: FAILED! => {}' >&2; exit 2`
	readErr, runErr := p.runCommand(exec.Command("sh", "-c", script), io.Discard)

	var exitErr *exec.ExitError
	if readErr != nil || !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 2 {
		t.Errorf("readErr = %v, runErr = %v, want nil and exit status 2", readErr, runErr)
	}
	if want := (PlaybookStats{OK: 500, Failed: 1}); *p.stats != want {
		t.Errorf("stats = %+v, want %+v", *p.stats, want)
	}
}

// runWithShortDrain runs a shell script and returns the clean output, the log
// and the errors of runCommand.
func runWithShortDrain(t *testing.T, p *OutputProcessor, script string, delay time.Duration) (out, logged string, readErr, runErr error) {
	t.Helper()
	original := outputDrainTimeout
	outputDrainTimeout = 200 * time.Millisecond
	t.Cleanup(func() { outputDrainTimeout = original })
	log, err := os.CreateTemp(t.TempDir(), "log")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	p.logFile = log

	start := time.Now()
	w := &slowWriter{delay: delay}
	readErr, runErr = p.runCommand(exec.Command("sh", "-c", script), w)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("runCommand took %s", elapsed)
	}
	data, err := os.ReadFile(log.Name())
	if err != nil {
		t.Fatal(err)
	}
	return w.String(), string(data), readErr, runErr
}

// slowWriter is a terminal that blocks the first write.
type slowWriter struct {
	bytes.Buffer
	delay time.Duration
}

func (w *slowWriter) Write(b []byte) (int, error) {
	time.Sleep(w.delay)
	w.delay = 0
	return w.Buffer.Write(b)
}

func TestRunCommandKeepsLastFailureWhenTerminalIsSlow(t *testing.T) {
	const last = `fatal: [h]: FAILED! => {"msg": "boom"}`
	// The pause makes the first read return only the first line.
	const script = `echo "TASK [a] ***"; sleep 0.1; printf '%060000d\n' 0; echo "TASK [b] ***"; printf '%s' '` + last + `'; `
	tests := []struct {
		name     string
		end      string
		exitCode int
	}{
		{"exit code", "exit 2", 2},
		{"signal", "kill -TERM $$", -1},
		{"descendant keeps the pipe open", "sleep 3 & exit 2", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewOutputProcessor(OutputClean, nil, nil)
			out, logged, readErr, runErr := runWithShortDrain(t, p, script+tt.end, time.Second)

			var exitErr *exec.ExitError
			if readErr != nil || !errors.As(runErr, &exitErr) || exitErr.ExitCode() != tt.exitCode {
				t.Errorf("readErr = %v, runErr = %v, want nil and exit code %d", readErr, runErr, tt.exitCode)
			}
			if !strings.Contains(logged, last+"\n") {
				t.Errorf("the log has %d bytes and not the last failure", len(logged))
			}
			if !strings.Contains(out, "❌ (failed) b (boom)\n") {
				t.Errorf("the last failure is not in the output: %q", out)
			}
			if want := (PlaybookStats{Failed: 1}); *p.stats != want {
				t.Errorf("stats = %+v, want %+v", *p.stats, want)
			}
		})
	}
}

func TestRunCommandStopsAndWarnsWhenDescendantKeepsOutput(t *testing.T) {
	for name, descendant := range map[string]string{
		"idle":         "sleep 30",
		"slow writer":  "while echo tick; do sleep 0.05; done",
		"never pauses": "yes",
	} {
		t.Run(name, func(t *testing.T) {
			p := NewOutputProcessor(OutputClean, nil, nil)
			script := `echo "TASK [a] ***"; echo "ok: [h]"; ` + descendant + ` &`
			out, logged, readErr, runErr := runWithShortDrain(t, p, script, 0)

			if readErr != nil || runErr != nil {
				t.Errorf("readErr = %v, runErr = %v, want no error", readErr, runErr)
			}
			if p.stats.OK != 1 {
				t.Errorf("stats = %+v, want one ok task", *p.stats)
			}
			if !strings.Contains(out, outputOpenWarning) || !strings.Contains(logged, outputOpenWarning) {
				t.Errorf("no warning in the output or in the log")
			}
		})
	}
}
