package tools

import (
	"context"
	_ "embed"
	"fmt"
	"strings"
	"time"

	fantasy "github.com/tigerAgent/tigerAgent/internal/llm/agent"
	"github.com/tigerAgent/tigerAgent/internal/shell"
)

const (
	JobOutputToolName = "job_output"

	// jobOutputMaxWait caps how long a single job_output call with wait=true
	// will block for the background shell to finish. Without this cap the call
	// inherits the 10-minute toolExecutionTimeout and a long-running job (dev
	// server, build watch) blocks the whole agent loop until the user
	// interrupts. 30s is enough for short commands to complete while keeping
	// long-running jobs responsive: the caller gets current output plus a
	// "still running" hint and can poll again.
	jobOutputMaxWait = 30 * time.Second
)

//go:embed job_output.md
var jobOutputDescription string

type JobOutputParams struct {
	ShellID string `json:"shell_id" description:"The ID of the background shell to retrieve output from"`
	Wait    bool   `json:"wait" description:"If true, block until the background shell completes before returning output"`
}

type JobOutputResponseMetadata struct {
	ShellID          string `json:"shell_id"`
	Command          string `json:"command"`
	Description      string `json:"description"`
	Done             bool   `json:"done"`
	WorkingDirectory string `json:"working_directory"`
}

func NewJobOutputTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		JobOutputToolName,
		jobOutputDescription,
		func(ctx context.Context, params JobOutputParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.ShellID == "" {
				return fantasy.NewTextErrorResponse("missing shell_id"), nil
			}

			bgManager := shell.GetBackgroundShellManager()
			bgShell, ok := bgManager.Get(params.ShellID)
			if !ok {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("background shell not found: %s", params.ShellID)), nil
			}

			waitTimedOut := false
			if params.Wait {
				waitCtx, waitCancel := context.WithTimeout(ctx, jobOutputMaxWait)
				completed := bgShell.WaitContext(waitCtx)
				waitCancel()
				// If the parent context was cancelled (e.g. user interrupted
				// the turn), bail out immediately rather than returning stale
				// output that the model might act on.
				if ctx.Err() != nil {
					return fantasy.NewTextErrorResponse("job_output cancelled"), nil
				}
				waitTimedOut = !completed
			}

			stdout, stderr, done, err := bgShell.GetOutput()

			var outputParts []string
			if stdout != "" {
				outputParts = append(outputParts, stdout)
			}
			if stderr != "" {
				outputParts = append(outputParts, stderr)
			}

			status := "running"
			if done {
				status = "completed"
				if err != nil {
					exitCode := shell.ExitCode(err)
					if exitCode != 0 {
						outputParts = append(outputParts, fmt.Sprintf("Exit code %d", exitCode))
					}
				}
			} else if waitTimedOut {
				outputParts = append(outputParts, fmt.Sprintf("(job still running after %s; call job_output again later to check progress)", jobOutputMaxWait))
			}

			output := strings.Join(outputParts, "\n")
			output = TruncateOutput(output)

			metadata := JobOutputResponseMetadata{
				ShellID:          params.ShellID,
				Command:          bgShell.Command,
				Description:      bgShell.Description,
				Done:             done,
				WorkingDirectory: bgShell.WorkingDir,
			}

			if output == "" {
				output = BashNoOutput
			}

			result := fmt.Sprintf("Status: %s\n\n%s", status, output)
			return fantasy.WithResponseMetadata(fantasy.NewTextResponse(result), metadata), nil
		},
	)
}
