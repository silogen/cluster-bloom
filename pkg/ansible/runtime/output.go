package runtime

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// OutputMode defines how Ansible output should be displayed
type OutputMode string

const (
	OutputVerbose OutputMode = "verbose" // Full Ansible output (current behavior)
	OutputClean   OutputMode = "clean"   // Emoji-based summary per task
	OutputJSON    OutputMode = "json"    // Machine-readable JSON output
)

// OutputProcessor handles Ansible output processing and formatting
type OutputProcessor struct {
	mode         OutputMode
	logFile      *os.File
	stats        *PlaybookStats
	currentTask  string
	startTime    time.Time
	result       *TaskInfo // Worst result of the current task so far
	suppressNext bool
	pendingTask  bool
	config       map[string]string // Configuration values (e.g., CLUSTERFORGE_RELEASE, DOMAIN)
	joinInfo     string            // Captured join information from Display join information task
}

// NewOutputProcessor creates a new output processor
func NewOutputProcessor(mode OutputMode, logFile *os.File, config map[string]string) *OutputProcessor {
	return &OutputProcessor{
		mode:      mode,
		logFile:   logFile,
		stats:     &PlaybookStats{},
		config:    config,
		startTime: time.Now(),
	}
}

// outputDrainTimeout limits the wait for a descendant process that keeps the
// output open after the command itself exits.
var outputDrainTimeout = 5 * time.Second

// maxLateOutput stops a descendant that writes without end. It is larger than
// the pipe (64 KiB by default), so it always includes the output of the command.
const maxLateOutput = 1 << 20

const outputOpenWarning = "Warning: a process that Ansible started keeps the output open. Its later output is not in bloom.log."

// commandOutput reads the output pipe of a command. After the read deadline
// expires, it first collects the data in the pipe into memory, so that a slow
// terminal cannot use up the time to read it.
type commandOutput struct {
	pipe    *os.File
	late    bytes.Buffer
	lateErr error // Result of the collection, nil before it
}

func (o *commandOutput) Read(b []byte) (int, error) {
	if o.lateErr == nil {
		n, err := o.pipe.Read(b)
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return n, err
		}
		o.pipe.SetReadDeadline(time.Now().Add(outputDrainTimeout))
		_, o.lateErr = io.CopyN(&o.late, o.pipe, maxLateOutput)
		if o.lateErr == nil {
			o.lateErr = os.ErrDeadlineExceeded
		}
	}
	n, err := o.late.Read(b)
	if err == io.EOF {
		err = o.lateErr
	}
	return n, err
}

// runCommand runs cmd and processes its stdout and stderr as one stream, so
// that the lines keep their order and only one goroutine uses the processor.
func (p *OutputProcessor) runCommand(cmd *exec.Cmd, output io.Writer) (readErr, runErr error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create output pipe: %w", err)
	}
	cmd.Stdout = writer
	cmd.Stderr = writer

	err = cmd.Start()
	writer.Close() // The reader gets EOF only when no process has this end open
	if err != nil {
		reader.Close()
		return nil, err
	}

	done := make(chan error, 1)
	go func() {
		err := p.ProcessStream(&commandOutput{pipe: reader}, output)
		reader.Close() // If the reader stops early, cmd must not block on a full pipe
		done <- err
	}()

	runErr = cmd.Wait()
	reader.SetReadDeadline(time.Now()) // Tells commandOutput that the command exited
	readErr = <-done
	if errors.Is(readErr, os.ErrDeadlineExceeded) {
		fmt.Fprintln(output, outputOpenWarning)
		if p.logFile != nil {
			p.logFile.WriteString(outputOpenWarning + "\n")
		}
		readErr = nil
	}
	return readErr, runErr
}

// ProcessStream reads from input and writes processed output to output
func (p *OutputProcessor) ProcessStream(input io.Reader, output io.Writer) error {
	reader := bufio.NewReader(input)

	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			p.processLine(strings.TrimRight(line, "\r\n"), output)
		}
		if err != nil {
			p.finishTask(output)
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// processLine logs a single line of Ansible output and displays it
func (p *OutputProcessor) processLine(line string, output io.Writer) {
	// Always write to log file
	if p.logFile != nil {
		p.logFile.WriteString(line + "\n")
	}

	if p.mode == OutputClean {
		p.processCleanMode(line, output)
	} else if line != "" {
		// Verbose and JSON mode: passthrough everything
		fmt.Fprintln(output, line)
	}
}

// processCleanMode handles clean output formatting
func (p *OutputProcessor) processCleanMode(line string, output io.Writer) {
	// Check for task header
	if taskName, ok := ParseTaskHeader(line); ok {
		p.finishTask(output)
		p.currentTask = taskName

		// Print without newline so the result can overwrite it
		fmt.Fprint(output, "⏳ "+taskName)
		p.pendingTask = true
		return
	}

	// "PLAY [name]" or "PLAY RECAP"
	if strings.HasPrefix(line, "PLAY ") {
		p.finishTask(output)
		return
	}

	// Ansible prints this line after the failure that it ignores
	if line == "...ignoring" {
		if p.result != nil && (p.result.Status == TaskStatusFailed || p.result.Status == TaskStatusUnreachable) {
			p.result.Status = TaskStatusIgnored
		}
		return
	}

	// Check for task result. A loop prints one result for each item.
	if taskInfo, ok := ParseTaskResult(line); ok {
		if p.result == nil || taskInfo.Status.severity() > p.result.Status.severity() {
			p.result = taskInfo
		}
		return
	}

	// Capture join information from "Display join information" task
	// Use case-insensitive matching and check for partial matches to be more robust
	if strings.Contains(strings.ToLower(p.currentTask), "display join") {
		// Trim spaces and check for msg and cluster content (handles indented JSON)
		trimmedLine := strings.TrimSpace(line)
		if strings.Contains(trimmedLine, "\"msg\":") && strings.Contains(trimmedLine, "Cluster setup complete!") {
			// Extract the join information message from the JSON output
			p.joinInfo = p.extractJoinInfoMessage(trimmedLine)
		}
	}
}

// finishTask counts and prints the result of the current task, if it has one
func (p *OutputProcessor) finishTask(output io.Writer) {
	if p.pendingTask {
		// Erase the ⏳ pending line
		fmt.Fprint(output, "\033[2K\r")
		p.pendingTask = false
	}
	if p.result == nil || p.currentTask == "" {
		return
	}
	result := p.result
	p.result = nil

	p.stats.Record(result.Status)

	line := fmt.Sprintf("%s %s", p.getEmoji(result.Status), p.currentTask)

	// Add message if available and not too verbose. Flatten to a single
	// line (collapsing newlines/whitespace) so multi-line fail messages
	// don't dump blank lines and box-art on screen; the full text is
	// still written verbatim to bloom.log. Skip entirely when the task
	// name already directs the user to the log (e.g. "... see 'tail
	// bloom.log' for full details"), so the summary isn't duplicated.
	selfDescribing := strings.Contains(strings.ToLower(p.currentTask), "for full details")
	if !selfDescribing && result.Message != "" && !strings.Contains(result.Message, "{") {
		if msg := flattenMessage(result.Message); msg != "" {
			line += fmt.Sprintf(" (%s)", msg)
		}
	}

	fmt.Fprintln(output, line)
}

var whitespaceRunRegex = regexp.MustCompile(`\s+`)

// flattenMessage collapses a (possibly multi-line) task message into a single
// tidy line for clean-mode display: newlines and repeated whitespace become a
// single space and the result is rune-safe truncated. The full, unmodified
// message is still written to bloom.log by ProcessStream.
func flattenMessage(msg string) string {
	msg = whitespaceRunRegex.ReplaceAllString(msg, " ")
	msg = strings.TrimSpace(msg)

	const maxLen = 240
	if runes := []rune(msg); len(runes) > maxLen {
		msg = string(runes[:maxLen-3]) + "..."
	}
	return msg
}

// getEmoji returns the emoji for a given task status
func (p *OutputProcessor) getEmoji(status TaskStatus) string {
	switch status {
	case TaskStatusOK:
		return "✅ (ok)"
	case TaskStatusChanged:
		return "🔄 (changed)"
	case TaskStatusFailed:
		return "❌ (failed)"
	case TaskStatusSkipped:
		return "⏭️ (skipped)"
	case TaskStatusUnreachable:
		return "⛔ (unreachable)"
	case TaskStatusIgnored:
		return "🙈 (ignored)"
	default:
		return "•"
	}
}

// PrintSummary prints the final playbook summary
func (p *OutputProcessor) PrintSummary() {
	if p.mode != OutputClean {
		return
	}

	duration := time.Since(p.startTime)

	fmt.Println()
	fmt.Printf("Playbook complete: %s\n", p.stats.Summary())
	fmt.Printf("Total time: %s\n", formatDuration(duration))

	// Print join information if available
	if p.joinInfo != "" {
		fmt.Println()
		fmt.Print(p.joinInfo)
		fmt.Println()
	}

	// The ClusterForge deployment banner + credentials block used to print here
	// based on config alone (CLUSTERFORGE_RELEASE + DOMAIN set), regardless of
	// whether cluster-forge was actually deployed. It now lives in the top-level
	// bloom process (cmd.printClusterForgeSummary), which runs on the host and
	// can check for real deployment evidence via kubectl before printing — this
	// ansible child pivot-roots into a bundled rootfs and cannot reliably query
	// the cluster.
}

// extractJoinInfoMessage extracts join information from Ansible debug output
func (p *OutputProcessor) extractJoinInfoMessage(line string) string {
	// The line from your log appears to start directly with: "msg": "content..."
	// Let's use a regex to properly extract the message content
	msgPattern := `"msg":\s*"(.*)"`
	re := regexp.MustCompile(msgPattern)
	matches := re.FindStringSubmatch(line)

	if len(matches) < 2 {
		return ""
	}

	// Extract the message content
	msg := matches[1]

	// Replace escaped newlines with actual newlines
	msg = strings.ReplaceAll(msg, "\\n", "\n")
	// Replace escaped quotes
	msg = strings.ReplaceAll(msg, "\\\"", "\"")

	return msg
}

// formatDuration formats a duration into a human-readable string
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}

	minutes := int(d.Minutes())
	seconds := int(d.Seconds()) % 60

	if minutes < 60 {
		return fmt.Sprintf("%dm %ds", minutes, seconds)
	}

	hours := minutes / 60
	minutes = minutes % 60

	return fmt.Sprintf("%dh %dm %ds", hours, minutes, seconds)
}
