package managed

import (
	"sort"
	"sync"
	"time"
)

// Job is one asynchronous install, repair or uninstall operation.
type Job struct {
	mu      sync.Mutex
	info    JobInfo
	version string
	cancel  func()
}

func newJob(name, target, action, version string) *Job {
	return &Job{
		info: JobInfo{
			JobID:  newJobID(),
			Name:   name,
			Target: target,
			Action: action, Status: JobQueued,
			StartedAt: time.Now(),
		},
		version: version,
	}
}

func (j *Job) snapshot() JobInfo {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.info
	return out
}

func (j *Job) setCancel(cancel func()) {
	j.mu.Lock()
	j.cancel = cancel
	j.mu.Unlock()
}

func (j *Job) setPhase(phase string, percent int, message string) {
	defer publishJob(j.snapshot())
	j.mu.Lock()
	defer j.mu.Unlock()
	j.info.Status = JobRunning
	j.info.Phase = phase
	j.info.Percent = percent
	if message != "" {
		j.info.Message = message
	}
}

func (j *Job) appendLog(text string) {
	if text == "" {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.info.LogTail += text
	const max = 32 * 1024
	if len(j.info.LogTail) > max {
		j.info.LogTail = j.info.LogTail[len(j.info.LogTail)-max:]
	}
}

func (j *Job) finish(status JobStatus, reason, errText string, fix *Fix) {
	defer publishJob(j.snapshot())
	j.mu.Lock()
	defer j.mu.Unlock()
	j.info.Status = status
	j.info.Reason = reason
	j.info.Error = errText
	j.info.Fix = fix
	j.info.FinishedAt = time.Now()
	if status == JobSucceeded {
		j.info.Percent = 100
	}
}

func (j *Job) cancelFunc() func() {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cancel
}

// Jobs returns all known jobs, newest first.
func (m *Manager) Jobs() []JobInfo {
	m.mu.Lock()
	order := append([]string(nil), m.order...)
	jobs := make(map[string]*Job, len(m.jobs))
	for id, job := range m.jobs {
		jobs[id] = job
	}
	m.mu.Unlock()

	out := make([]JobInfo, 0, len(order))
	for i := len(order) - 1; i >= 0; i-- {
		if job, ok := jobs[order[i]]; ok {
			out = append(out, job.snapshot())
		}
	}
	sort.SliceStable(out, func(i, k int) bool {
		return out[i].StartedAt.After(out[k].StartedAt)
	})
	return out
}

// Job returns one job by ID.
func (m *Manager) Job(id string) (JobInfo, bool) {
	m.mu.Lock()
	job, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok {
		return JobInfo{}, false
	}
	return job.snapshot(), true
}

// CancelJob cancels a running job. It returns false when the job is unknown
// or already finished.
func (m *Manager) CancelJob(id string) bool {
	m.mu.Lock()
	job, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok {
		return false
	}
	info := job.snapshot()
	if info.Status != JobQueued && info.Status != JobRunning {
		return false
	}
	if cancel := job.cancelFunc(); cancel != nil {
		cancel()
		return true
	}
	return false
}

func (m *Manager) registerJob(job *Job) {
	m.mu.Lock()
	m.jobs[job.info.JobID] = job
	m.order = append(m.order, job.info.JobID)
	m.running[job.info.Name] = job.info.JobID
	m.mu.Unlock()
}

func (m *Manager) unregisterRunning(name, id string) {
	m.mu.Lock()
	if m.running[name] == id {
		delete(m.running, name)
	}
	m.mu.Unlock()
}

func (m *Manager) runningJob(name string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.running[name]
	return id, ok
}

func (m *Manager) sameJob(name, action, version string) *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.running[name]
	if !ok {
		return nil
	}
	job := m.jobs[id]
	if job == nil {
		return nil
	}
	info := job.snapshot()
	if info.Name == name && info.Action == action && job.version == version {
		return job
	}
	return nil
}

func (m *Manager) conflict(name string) *ConflictError {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.running[name]; ok {
		return &ConflictError{ExistingJobID: id}
	}
	return nil
}

func newJobID() string {
	return "lspjob_" + time.Now().UTC().Format("20060102T150405.000000000")
}
