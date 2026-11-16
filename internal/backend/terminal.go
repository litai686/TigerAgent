package backend

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/proto"
	"github.com/tigerAgent/tigerAgent/internal/pubsub"
	"github.com/tigerAgent/tigerAgent/internal/shell"
	"github.com/tigerAgent/tigerAgent/internal/terminal"
)

// Terminal job output limits for GET .../shell-jobs/{jid}.
const (
	defaultShellJobTailBytes = 64 * 1024
	maxShellJobTailBytes     = 256 * 1024
)

// terminalEnabled reports options.terminal_enabled (default true). A nil
// config store (tests, stripped-down embeddings) keeps the default.
func (b *Backend) terminalEnabled() bool {
	if b.cfg == nil {
		return true
	}
	return b.cfg.Config().TerminalEnabled()
}

func (b *Backend) requireTerminalEnabled() error {
	if !b.terminalEnabled() {
		return terminal.ErrDisabled
	}
	return nil
}

// ListTerminals returns the workspace's interactive terminal sessions and
// quotas. The kind filter is accepted for compatibility: "pty" and "ssh"
// select interactive sessions and "all" (or empty) returns every session.
func (b *Backend) ListTerminals(workspaceID, kindFilter string) (proto.TerminalList, error) {
	if err := b.requireTerminalEnabled(); err != nil {
		return proto.TerminalList{}, err
	}
	if _, err := b.GetWorkspace(workspaceID); err != nil {
		return proto.TerminalList{}, err
	}
	switch kindFilter {
	case "", "ssh", "pty", "all":
	default:
		return proto.TerminalList{}, terminal.ErrTargetInvalid
	}
	mgr := terminal.GetManager()
	sessions := mgr.List(workspaceID)
	infos := make([]proto.TerminalInfo, 0, len(sessions))
	for _, s := range sessions {
		infos = append(infos, terminalInfoToProto(s.Info()))
	}
	limits := mgr.Limits()
	return proto.TerminalList{
		Terminals: infos,
		Limits: proto.TerminalLimits{
			MaxSessions:        limits.MaxSessionsPerWorkspace,
			ScrollbackBytes:    limits.ScrollbackBytes,
			IdleTimeoutSeconds: int(limits.IdleTimeout / time.Second),
		},
	}, nil
}

// CreateTerminal creates an interactive terminal for a configured target.
// Targets are resolved by ID and never accept an ad-hoc host from the
// request. "ssh" is accepted as a legacy alias for kind=pty; the kind cannot
// be omitted because there is no non-interactive console any more.
func (b *Backend) CreateTerminal(workspaceID string, req proto.TerminalCreateRequest) (proto.TerminalInfo, error) {
	if err := b.requireTerminalEnabled(); err != nil {
		return proto.TerminalInfo{}, err
	}
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return proto.TerminalInfo{}, err
	}

	switch strings.TrimSpace(req.Kind) {
	case string(terminal.KindPTY), "ssh":
		if strings.TrimSpace(req.TargetID) == "" {
			return proto.TerminalInfo{}, terminal.ErrTargetInvalid
		}
		return b.createPTYTerminal(ws, req)
	default:
		return proto.TerminalInfo{}, terminal.ErrTargetInvalid
	}
}

func (b *Backend) createPTYTerminal(ws *Workspace, req proto.TerminalCreateRequest) (proto.TerminalInfo, error) {
	target, err := b.terminalTarget(strings.TrimSpace(req.TargetID))
	if err != nil {
		return proto.TerminalInfo{}, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = target.Name
	}
	session, err := terminal.GetManager().Create(terminal.CreateOptions{
		WorkspaceID:   ws.ID,
		WorkspacePath: ws.Path,
		Name:          name,
		Env:           append(os.Environ(), ws.Env...),
		Target:        &target,
		Cols:          req.Cols,
		Rows:          req.Rows,
		ControllerID:  strings.TrimSpace(req.ClientID),
		Notify:        b.terminalEventPublisher(ws),
	})
	if err != nil {
		return proto.TerminalInfo{}, err
	}
	info := session.Info()
	slog.Info("terminal created", "workspace", ws.ID, "terminal", info.ID, "kind", info.Kind,
		"target", target.ID, "transport", target.Transport, "host", target.Host, "user", target.User)
	return terminalInfoToProto(info), nil
}

func (b *Backend) terminalEventPublisher(ws *Workspace) func(terminal.Event) {
	return func(ev terminal.Event) {
		ws.SendEvent(pubsub.Event[terminal.Event]{
			Type:    pubsub.UpdatedEvent,
			Payload: ev,
		})
	}
}

// TerminalOutput returns chunks after the given cursor.
func (b *Backend) TerminalOutput(workspaceID, terminalID string, after int64, limitBytes int) (proto.TerminalOutput, error) {
	if err := b.requireTerminalEnabled(); err != nil {
		return proto.TerminalOutput{}, err
	}
	if _, err := b.GetWorkspace(workspaceID); err != nil {
		return proto.TerminalOutput{}, err
	}
	session, err := terminal.GetManager().Get(workspaceID, terminalID)
	if err != nil {
		return proto.TerminalOutput{}, err
	}
	out := session.Output(after, terminal.ClampOutputLimit(limitBytes))
	chunks := make([]proto.TerminalChunk, 0, len(out.Chunks))
	for _, c := range out.Chunks {
		encoding := "base64"
		data := base64.StdEncoding.EncodeToString([]byte(c.Data))
		if c.Stream == terminal.StreamSystem {
			encoding = ""
			data = c.Data
		}
		chunks = append(chunks, proto.TerminalChunk{Seq: c.Seq, Stream: c.Stream, Encoding: encoding, Data: data})
	}
	return proto.TerminalOutput{
		TerminalID:  terminalID,
		Kind:        string(session.Kind()),
		State:       out.State,
		ExitCode:    out.ExitCode,
		Chunks:      chunks,
		NextAfter:   out.NextAfter,
		FirstSeq:    out.FirstSeq,
		OutputBytes: out.OutputBytes,
		Truncated:   out.Truncated,
	}, nil
}

// DeleteTerminal closes a session. It is idempotent: a missing id is treated
// as already closed.
func (b *Backend) DeleteTerminal(ctx context.Context, workspaceID, terminalID string) error {
	if err := b.requireTerminalEnabled(); err != nil {
		return err
	}
	if _, err := b.GetWorkspace(workspaceID); err != nil {
		return err
	}
	err := terminal.GetManager().Delete(ctx, workspaceID, terminalID)
	if err != nil && !errors.Is(err, terminal.ErrNotFound) {
		return err
	}
	slog.Info("terminal closed", "workspace", workspaceID, "terminal", terminalID)
	return nil
}

// ListTerminalTargets returns the redacted SSH target list.
func (b *Backend) ListTerminalTargets() (proto.TerminalTargetList, error) {
	if err := b.requireTerminalEnabled(); err != nil {
		return proto.TerminalTargetList{}, err
	}
	infos, err := b.terminalTargetInfos()
	if err != nil {
		logTerminalTargetsInvalid(err)
		return proto.TerminalTargetList{}, err
	}
	targets := make([]proto.TerminalTargetInfo, 0, len(infos))
	for _, info := range infos {
		targets = append(targets, proto.TerminalTargetInfo{
			ID:        info.ID,
			Name:      info.Name,
			Transport: info.Transport,
			Host:      info.Host,
			Port:      info.Port,
			User:      info.User,
			Auth:      info.Auth,
			HostKey:   info.HostKey,
			Disabled:  info.Disabled,
		})
	}
	return proto.TerminalTargetList{
		Targets: targets,
		Limits:  proto.TerminalTargetLimits{MaxTargets: terminalTargetsMaxCount},
	}, nil
}

// InputTerminal writes raw bytes to an SSH session.
func (b *Backend) InputTerminal(workspaceID, terminalID string, req proto.TerminalInputRequest) (proto.TerminalInputResponse, error) {
	if err := b.requireTerminalEnabled(); err != nil {
		return proto.TerminalInputResponse{}, err
	}
	if _, err := b.GetWorkspace(workspaceID); err != nil {
		return proto.TerminalInputResponse{}, err
	}
	session, err := terminal.GetManager().Get(workspaceID, terminalID)
	if err != nil {
		return proto.TerminalInputResponse{}, err
	}
	data, err := decodeTerminalInput(req)
	if err != nil {
		return proto.TerminalInputResponse{}, err
	}
	if err := session.Input(strings.TrimSpace(req.ClientID), data); err != nil {
		return proto.TerminalInputResponse{}, err
	}
	return proto.TerminalInputResponse{Accepted: true}, nil
}

func decodeTerminalInput(req proto.TerminalInputRequest) ([]byte, error) {
	if req.Data == "" {
		return nil, terminal.ErrInputInvalid
	}
	var data []byte
	switch strings.ToLower(strings.TrimSpace(req.Encoding)) {
	case "", "utf8":
		data = []byte(req.Data)
	case "base64":
		decoded, err := base64.StdEncoding.DecodeString(req.Data)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", terminal.ErrInputInvalid, err)
		}
		data = decoded
	default:
		return nil, terminal.ErrInputInvalid
	}
	if len(data) == 0 {
		return nil, terminal.ErrInputInvalid
	}
	if len(data) > terminal.InputQueueBytes {
		return nil, terminal.ErrInputTooLarge
	}
	return data, nil
}

// ResizeTerminal applies a PTY size to an SSH session.
func (b *Backend) ResizeTerminal(workspaceID, terminalID string, req proto.TerminalResizeRequest) (proto.TerminalResizeResponse, error) {
	if err := b.requireTerminalEnabled(); err != nil {
		return proto.TerminalResizeResponse{}, err
	}
	if _, err := b.GetWorkspace(workspaceID); err != nil {
		return proto.TerminalResizeResponse{}, err
	}
	session, err := terminal.GetManager().Get(workspaceID, terminalID)
	if err != nil {
		return proto.TerminalResizeResponse{}, err
	}
	if err := session.Resize(strings.TrimSpace(req.ClientID), req.Cols, req.Rows); err != nil {
		return proto.TerminalResizeResponse{}, err
	}
	return proto.TerminalResizeResponse{Cols: req.Cols, Rows: req.Rows}, nil
}

// AttachTerminal acquires or renews the SSH controller lease.
func (b *Backend) AttachTerminal(workspaceID, terminalID string, req proto.TerminalAttachRequest) (proto.TerminalAttachResponse, error) {
	if err := b.requireTerminalEnabled(); err != nil {
		return proto.TerminalAttachResponse{}, err
	}
	if _, err := b.GetWorkspace(workspaceID); err != nil {
		return proto.TerminalAttachResponse{}, err
	}
	session, err := terminal.GetManager().Get(workspaceID, terminalID)
	if err != nil {
		return proto.TerminalAttachResponse{}, err
	}
	controller, expires, err := session.Attach(strings.TrimSpace(req.ClientID), req.Force)
	if err != nil {
		return proto.TerminalAttachResponse{}, err
	}
	return proto.TerminalAttachResponse{
		TerminalID:   terminalID,
		ControllerID: controller,
		ExpiresAt:    expires.UTC().Format(time.RFC3339),
	}, nil
}

// ReleaseTerminal releases the controller lease when held by clientID.
func (b *Backend) ReleaseTerminal(workspaceID, terminalID, clientID string) error {
	if err := b.requireTerminalEnabled(); err != nil {
		return err
	}
	if _, err := b.GetWorkspace(workspaceID); err != nil {
		return err
	}
	session, err := terminal.GetManager().Get(workspaceID, terminalID)
	if err != nil {
		return err
	}
	session.Release(strings.TrimSpace(clientID))
	return nil
}

// ListShellJobs returns the agent's background jobs that belong to the
// workspace. Ownership is inferred from the job's working directory because
// the background manager is process-global.
func (b *Backend) ListShellJobs(workspaceID string) (proto.ShellJobList, error) {
	if err := b.requireTerminalEnabled(); err != nil {
		return proto.ShellJobList{}, err
	}
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return proto.ShellJobList{}, err
	}
	root, err := WorkspaceRoot(ws.Path)
	if err != nil {
		return proto.ShellJobList{}, err
	}

	mgr := shell.GetBackgroundShellManager()
	ids := mgr.List()
	jobs := make([]proto.ShellJobInfo, 0, len(ids))
	for _, id := range ids {
		bg, ok := mgr.Get(id)
		if !ok || !jobInWorkspace(bg.WorkingDir, root) {
			continue
		}
		stdoutLen, stderrLen, done, execErr := bg.OutputStats()
		job := proto.ShellJobInfo{
			ID:          bg.ID,
			Command:     bg.Command,
			Description: bg.Description,
			WorkingDir:  bg.WorkingDir,
			State:       shellJobState(done),
			OutputBytes: stdoutLen + stderrLen,
		}
		if done {
			code := shell.ExitCode(execErr)
			job.ExitCode = &code
		}
		jobs = append(jobs, job)
	}
	sort.Slice(jobs, func(i, j int) bool { return shellJobIDLess(jobs[i].ID, jobs[j].ID) })
	return proto.ShellJobList{Jobs: jobs}, nil
}

// ShellJobOutput returns the tail of a background job's output.
func (b *Backend) ShellJobOutput(workspaceID, jobID string, tailBytes int) (proto.ShellJobOutput, error) {
	if err := b.requireTerminalEnabled(); err != nil {
		return proto.ShellJobOutput{}, err
	}
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return proto.ShellJobOutput{}, err
	}
	root, err := WorkspaceRoot(ws.Path)
	if err != nil {
		return proto.ShellJobOutput{}, err
	}
	bg, ok := shell.GetBackgroundShellManager().Get(jobID)
	if !ok || !jobInWorkspace(bg.WorkingDir, root) {
		return proto.ShellJobOutput{}, terminal.ErrJobNotFound
	}

	limit := tailBytes
	if limit <= 0 {
		limit = defaultShellJobTailBytes
	}
	if limit > maxShellJobTailBytes {
		limit = maxShellJobTailBytes
	}
	stdout, stderr, truncated, done, execErr := bg.OutputTail(limit)
	out := proto.ShellJobOutput{
		ID:        bg.ID,
		State:     shellJobState(done),
		Stdout:    stdout,
		Stderr:    stderr,
		Truncated: truncated,
	}
	if done {
		code := shell.ExitCode(execErr)
		out.ExitCode = &code
	}
	return out, nil
}

// KillShellJob terminates a background job owned by the workspace.
func (b *Backend) KillShellJob(workspaceID, jobID string) error {
	if err := b.requireTerminalEnabled(); err != nil {
		return err
	}
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}
	root, err := WorkspaceRoot(ws.Path)
	if err != nil {
		return err
	}
	mgr := shell.GetBackgroundShellManager()
	bg, ok := mgr.Get(jobID)
	if !ok || !jobInWorkspace(bg.WorkingDir, root) {
		return terminal.ErrJobNotFound
	}
	if err := mgr.Kill(jobID); err != nil {
		return terminal.ErrJobNotFound
	}
	slog.Info("shell job killed", "workspace", workspaceID, "job", jobID)
	return nil
}

func terminalInfoToProto(info terminal.Info) proto.TerminalInfo {
	var connectedAt string
	if info.ConnectedAt != nil {
		connectedAt = info.ConnectedAt.UTC().Format(time.RFC3339)
	}
	return proto.TerminalInfo{
		ID:           info.ID,
		Name:         info.Name,
		Kind:         string(info.Kind),
		TargetID:     info.TargetID,
		TargetLabel:  info.TargetLabel,
		State:        info.State,
		LastExitCode: info.LastExitCode,
		Cols:         info.Cols,
		Rows:         info.Rows,
		ControllerID: info.ControllerID,
		ConnectedAt:  connectedAt,
		CreatedAt:    info.CreatedAt.UTC().Format(time.RFC3339),
		LastActiveAt: info.LastActiveAt.UTC().Format(time.RFC3339),
		OutputBytes:  info.OutputBytes,
	}
}

func shellJobState(done bool) string {
	if done {
		return "completed"
	}
	return "running"
}

// jobInWorkspace reports whether the job's working directory lives inside the
// workspace root. It canonicalises the directory the same way WorkspaceRoot
// canonicalises the root; a failure to resolve means "not ours".
func jobInWorkspace(dir, root string) bool {
	if dir == "" {
		return false
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	return PathWithin(abs, root)
}

// shellJobIDLess orders numeric ids ("2" before "10") while keeping
// non-numeric ids lexicographic.
func shellJobIDLess(a, b string) bool {
	ai, aerr := strconv.Atoi(a)
	bi, berr := strconv.Atoi(b)
	if aerr == nil && berr == nil {
		return ai < bi
	}
	if aerr == nil {
		return true
	}
	if berr == nil {
		return false
	}
	return a < b
}
