// Package sync copies blobs and manifests from the origin to the mirrors. It
// owns the local task queue and the object-storage credentials.
package sync

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, no cgo
)

// Job statuses.
const (
	StatusPending = "pending"
	StatusRunning = "running"
	StatusDone    = "done"
	StatusDead    = "dead"
)

// Enqueue priorities. They mirror httpapi.Priority*; the queue orders ready
// rows by priority descending.
const (
	PriorityLow    = 0
	PriorityNormal = 1
	PriorityHigh   = 2
)

// Job kinds.
const (
	KindBlob     = "blob"
	KindManifest = "manifest"
)

// MaxAttempts is the number of failures after which a job is dead.
const MaxAttempts = 5

// backoffSchedule is the delay after the first failures. The fifth failure
// marks the row dead, so the last entry is the ceiling of the schedule rather
// than a delay that is always used.
var backoffSchedule = []time.Duration{
	10 * time.Second,
	30 * time.Second,
	2 * time.Minute,
	10 * time.Minute,
	time.Hour,
}

const schema = `
CREATE TABLE IF NOT EXISTS sync_jobs (
  digest      TEXT    NOT NULL,
  repo        TEXT    NOT NULL,
  target      TEXT    NOT NULL,
  kind        TEXT    NOT NULL DEFAULT 'blob',
  tag         TEXT    NOT NULL DEFAULT '',
  status      TEXT    NOT NULL DEFAULT 'pending',
  priority    INTEGER NOT NULL DEFAULT 1,
  attempts    INTEGER NOT NULL DEFAULT 0,
  next_try_at INTEGER NOT NULL DEFAULT 0,
  last_error  TEXT,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  PRIMARY KEY (digest, target, tag)
);
CREATE INDEX IF NOT EXISTS idx_ready
  ON sync_jobs(status, next_try_at, priority DESC);
`

// Job is one (digest, target) row.
type Job struct {
	Digest string
	Repo   string
	Target string
	// Kind is KindBlob or KindManifest.
	Kind string
	// Tag is set on manifest jobs enqueued from a tag reference.
	Tag       string
	Status    string
	Priority  int
	Attempts  int
	NextTryAt int64
	LastError string
	CreatedAt int64
	UpdatedAt int64
}

// Queue is the local single-file task queue. One process writes it at a time;
// SQLite serialises transactions and the WAL keeps readers out of the way.
type Queue struct {
	db  *sql.DB
	now func() time.Time
	// writeMu serialises claim and fail transitions inside this process.
	writeMu sync.Mutex
}

// OpenQueue opens or creates the queue file. Callers that own the worker must
// call RequeueRunning once at startup; a second process that only enqueues
// (signpostd) must not, or it would release jobs the worker is running.
func OpenQueue(path string) (*Queue, error) {
	db, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create sync queue %s: %w", path, err)
	}
	// The SQLite VFS creates files mode 0600. In the single-container image
	// signpostd and syncd share the queue as different users of one group, so
	// make the database and its WAL side files group-writable.
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		_ = os.Chmod(name, 0o660)
	}
	return &Queue{db: db, now: time.Now}, nil
}

// OpenQueueReadOnly opens an existing queue for inspection.
func OpenQueueReadOnly(path string) (*Queue, error) {
	db, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &Queue{db: db, now: time.Now}, nil
}

func dsn(path string, readOnly bool) string {
	mode := "rwc"
	if readOnly {
		mode = "ro"
	}
	return "file:" + path + "?mode=" + mode + "&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
}

// Close releases the database handle.
func (q *Queue) Close() error { return q.db.Close() }

// Enqueue adds a blob job. Re-enqueueing an existing pair keeps the original
// row, including the repository recorded at first enqueue.
func (q *Queue) Enqueue(ctx context.Context, digest, repo, target string, priority int) error {
	return q.EnqueueJob(ctx, Job{Digest: digest, Repo: repo, Target: target, Kind: KindBlob}, priority)
}

// EnqueueJob adds any job. The key is (digest, target, tag): a blob job has no
// tag, and every tagged manifest job keeps its own row so two tags pointing at
// one digest each get their snapshot. Re-enqueueing a live pair keeps the
// original row, including the repository recorded first; re-enqueueing a dead
// row revives it.
func (q *Queue) EnqueueJob(ctx context.Context, job Job, priority int) error {
	if job.Kind == "" {
		job.Kind = KindBlob
	}
	now := q.now().Unix()
	_, err := q.db.ExecContext(ctx, `
INSERT INTO sync_jobs (digest, repo, target, kind, tag, status, priority, attempts, next_try_at, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?)
ON CONFLICT (digest, target, tag) DO UPDATE SET
  status = excluded.status,
  attempts = 0,
  next_try_at = 0,
  last_error = NULL,
  updated_at = excluded.updated_at
WHERE sync_jobs.status = 'dead'`,
		job.Digest, job.Repo, job.Target, job.Kind, job.Tag, StatusPending, priority, now, now)
	if err != nil {
		return fmt.Errorf("enqueue %s %s for %s: %w", job.Kind, job.Digest, job.Target, err)
	}
	return nil
}

// EnqueueAll adds a blob job for every target.
func (q *Queue) EnqueueAll(ctx context.Context, digest, repo string, targets []string, priority int) error {
	return q.EnqueueAllJobs(ctx, Job{Digest: digest, Repo: repo, Kind: KindBlob}, targets, priority)
}

// EnqueueAllJobs adds the same job for every target.
func (q *Queue) EnqueueAllJobs(ctx context.Context, job Job, targets []string, priority int) error {
	for _, target := range targets {
		job.Target = target
		if err := q.EnqueueJob(ctx, job, priority); err != nil {
			return err
		}
	}
	return nil
}

// Claim marks up to limit ready jobs running and returns them. The claim is one
// transaction, so two workers never own the same row.
func (q *Queue) Claim(ctx context.Context, limit int) ([]Job, error) {
	if limit <= 0 {
		return nil, nil
	}
	q.writeMu.Lock()
	defer q.writeMu.Unlock()

	conn, err := q.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return nil, err
	}
	rollback := func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }

	rows, err := conn.QueryContext(ctx, `
SELECT digest, repo, target, kind, tag, status, priority, attempts, next_try_at, COALESCE(last_error, ''), created_at, updated_at
FROM sync_jobs
WHERE status = ? AND next_try_at <= ?
ORDER BY priority DESC, next_try_at ASC, created_at ASC
LIMIT ?`, StatusPending, q.now().Unix(), limit)
	if err != nil {
		rollback()
		return nil, err
	}
	var jobs []Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.Digest, &job.Repo, &job.Target, &job.Kind, &job.Tag, &job.Status, &job.Priority,
			&job.Attempts, &job.NextTryAt, &job.LastError, &job.CreatedAt, &job.UpdatedAt); err != nil {
			_ = rows.Close()
			rollback()
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		rollback()
		return nil, err
	}
	_ = rows.Close()

	now := q.now().Unix()
	for i := range jobs {
		if _, err := conn.ExecContext(ctx,
			`UPDATE sync_jobs SET status = ?, updated_at = ? WHERE digest = ? AND target = ? AND status = ?`,
			StatusRunning, now, jobs[i].Digest, jobs[i].Target, StatusPending); err != nil {
			rollback()
			return nil, err
		}
		jobs[i].Status = StatusRunning
		jobs[i].UpdatedAt = now
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		rollback()
		return nil, err
	}
	return jobs, nil
}

// Complete marks a job done.
func (q *Queue) Complete(ctx context.Context, job Job) error {
	_, err := q.db.ExecContext(ctx,
		`UPDATE sync_jobs SET status = ?, last_error = NULL, updated_at = ? WHERE digest = ? AND target = ?`,
		StatusDone, q.now().Unix(), job.Digest, job.Target)
	return err
}

// Fail records a failure, schedules the retry or marks the job dead after the
// last attempt.
func (q *Queue) Fail(ctx context.Context, job Job, cause error) error {
	attempts := job.Attempts + 1
	status := StatusPending
	var nextTry int64
	if attempts >= MaxAttempts {
		status = StatusDead
	} else {
		nextTry = q.now().Add(backoffSchedule[attempts-1]).Unix()
	}
	_, err := q.db.ExecContext(ctx,
		`UPDATE sync_jobs SET status = ?, attempts = ?, next_try_at = ?, last_error = ?, updated_at = ?
		 WHERE digest = ? AND target = ?`,
		status, attempts, nextTry, cause.Error(), q.now().Unix(), job.Digest, job.Target)
	return err
}

// RequeueRunning returns rows owned by a dead worker to the pending pool.
func (q *Queue) RequeueRunning(ctx context.Context) error {
	_, err := q.db.ExecContext(ctx,
		`UPDATE sync_jobs SET status = ?, updated_at = ? WHERE status = ?`,
		StatusPending, q.now().Unix(), StatusRunning)
	return err
}

// Status returns every row for a digest, one per target.
func (q *Queue) Status(ctx context.Context, digest string) ([]Job, error) {
	rows, err := q.db.QueryContext(ctx, `
SELECT digest, repo, target, kind, tag, status, priority, attempts, next_try_at, COALESCE(last_error, ''), created_at, updated_at
FROM sync_jobs WHERE digest = ? ORDER BY target`, digest)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var jobs []Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.Digest, &job.Repo, &job.Target, &job.Kind, &job.Tag, &job.Status, &job.Priority,
			&job.Attempts, &job.NextTryAt, &job.LastError, &job.CreatedAt, &job.UpdatedAt); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// Counts returns the number of rows per status.
func (q *Queue) Counts(ctx context.Context) (map[string]int, error) {
	rows, err := q.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM sync_jobs GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	counts := map[string]int{}
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		counts[status] = n
	}
	return counts, rows.Err()
}

// Repos returns the repositories recorded in the queue, used when the origin
// cannot list repositories.
func (q *Queue) Repos(ctx context.Context) ([]string, error) {
	rows, err := q.db.QueryContext(ctx, `SELECT DISTINCT repo FROM sync_jobs ORDER BY repo`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var repos []string
	for rows.Next() {
		var repo string
		if err := rows.Scan(&repo); err != nil {
			return nil, err
		}
		repos = append(repos, repo)
	}
	return repos, rows.Err()
}
