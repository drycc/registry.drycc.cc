package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/drycc/signpost/internal/httpapi"
)

func testQueue(t *testing.T) (*Queue, *time.Time) {
	t.Helper()
	q, err := OpenQueue(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = q.Close() })
	now := time.Unix(1700000000, 0)
	q.now = func() time.Time { return now }
	return q, &now
}

const (
	digestA = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "sha256:" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestEnqueueIsIdempotent(t *testing.T) {
	q, _ := testQueue(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := q.Enqueue(ctx, digestA, "drycc/app", "aws_us", 1); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := q.Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts[StatusPending] != 1 {
		t.Fatalf("pending rows = %d, want 1", counts[StatusPending])
	}
}

func TestReenqueueKeepsOriginalRepo(t *testing.T) {
	q, _ := testQueue(t)
	ctx := context.Background()
	if err := q.Enqueue(ctx, digestA, "drycc/first", "aws_us", 1); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(ctx, digestA, "drycc/second", "aws_us", 1); err != nil {
		t.Fatal(err)
	}
	jobs, err := q.Status(ctx, digestA)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Repo != "drycc/first" {
		t.Fatalf("jobs = %+v, want the original repo", jobs)
	}
}

func TestClaimIsSingleOwner(t *testing.T) {
	q, _ := testQueue(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		digest := digestA
		if i%2 == 1 {
			digest = digestB
		}
		if err := q.Enqueue(ctx, digest, "drycc/app", "aws_us", 1); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			jobs, err := q.Claim(ctx, 10)
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			mu.Lock()
			total += len(jobs)
			mu.Unlock()
		}()
	}
	wg.Wait()

	// Digest A and B share a primary key, so only two rows exist.
	if total != 2 {
		t.Fatalf("claimed rows = %d, want 2 (one per digest/target pair)", total)
	}
	jobs, err := q.Claim(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("running rows were claimed twice: %+v", jobs)
	}
}

func TestClaimRespectsPriorityAndSchedule(t *testing.T) {
	q, now := testQueue(t)
	ctx := context.Background()
	if err := q.Enqueue(ctx, digestA, "drycc/app", "low", PriorityLow); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(ctx, digestB, "drycc/app", "high", PriorityHigh); err != nil {
		t.Fatal(err)
	}
	jobs, err := q.Claim(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Target != "high" {
		t.Fatalf("first claim = %+v, want the high priority job", jobs)
	}
	if err := q.Fail(ctx, jobs[0], errors.New("boom")); err != nil {
		t.Fatal(err)
	}
	// The failed job is not ready until its backoff expires.
	jobs, err = q.Claim(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Target != "low" {
		t.Fatalf("second claim = %+v, want only the low priority job", jobs)
	}
	*now = now.Add(11 * time.Second)
	jobs, err = q.Claim(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Target != "high" || jobs[0].Attempts != 1 {
		t.Fatalf("claim after backoff = %+v, want the retried high priority job", jobs)
	}
	if jobs, _ = q.Claim(ctx, 10); len(jobs) != 0 {
		t.Fatalf("running jobs were claimed twice: %+v", jobs)
	}
}

func TestBackoffSequenceAndDead(t *testing.T) {
	q, now := testQueue(t)
	ctx := context.Background()

	wantSchedule := []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour}
	if len(backoffSchedule) != len(wantSchedule) {
		t.Fatalf("schedule = %v, want %v", backoffSchedule, wantSchedule)
	}
	for i := range wantSchedule {
		if backoffSchedule[i] != wantSchedule[i] {
			t.Fatalf("schedule[%d] = %v, want %v", i, backoffSchedule[i], wantSchedule[i])
		}
	}

	if err := q.Enqueue(ctx, digestA, "drycc/app", "aws_us", PriorityNormal); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= MaxAttempts; attempt++ {
		jobs, err := q.Claim(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) != 1 {
			t.Fatalf("attempt %d: claimed %d jobs", attempt, len(jobs))
		}
		job := jobs[0]
		if job.Attempts != attempt-1 {
			t.Fatalf("attempt %d: job.Attempts = %d", attempt, job.Attempts)
		}
		if err := q.Fail(ctx, job, errors.New("boom")); err != nil {
			t.Fatal(err)
		}
		rows, err := q.Status(ctx, digestA)
		if err != nil {
			t.Fatal(err)
		}
		row := rows[0]
		if attempt >= MaxAttempts {
			if row.Status != StatusDead {
				t.Fatalf("after failure %d status = %q, want dead", attempt, row.Status)
			}
			if row.Attempts != MaxAttempts {
				t.Fatalf("dead row attempts = %d, want %d", row.Attempts, MaxAttempts)
			}
			break
		}
		if row.Status != StatusPending {
			t.Fatalf("after failure %d status = %q", attempt, row.Status)
		}
		wantNext := now.Add(backoffSchedule[attempt-1]).Unix()
		if row.NextTryAt != wantNext {
			t.Fatalf("after failure %d next try = %d, want %d", attempt, row.NextTryAt, wantNext)
		}
		*now = time.Unix(row.NextTryAt, 0)
	}
}

func TestRequeueRunningOnRestart(t *testing.T) {
	q, _ := testQueue(t)
	ctx := context.Background()
	if err := q.Enqueue(ctx, digestA, "drycc/app", "aws_us", PriorityNormal); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Claim(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := q.RequeueRunning(ctx); err != nil {
		t.Fatal(err)
	}
	jobs, err := q.Claim(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatal("job was not claimable after the worker restart")
	}
}

func TestCompleteRemovesFromReadySet(t *testing.T) {
	q, _ := testQueue(t)
	ctx := context.Background()
	if err := q.Enqueue(ctx, digestA, "drycc/app", "aws_us", PriorityNormal); err != nil {
		t.Fatal(err)
	}
	jobs, err := q.Claim(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Complete(ctx, jobs[0]); err != nil {
		t.Fatal(err)
	}
	rows, err := q.Status(ctx, digestA)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Status != StatusDone {
		t.Fatalf("rows = %+v", rows)
	}
	if again, _ := q.Claim(ctx, 1); len(again) != 0 {
		t.Fatalf("done job was claimed: %+v", again)
	}
}

// The queue and the HTTP layer must agree on the priority values.
func TestPrioritiesMatchHTTPAPI(t *testing.T) {
	if PriorityLow != httpapi.PriorityLow || PriorityNormal != httpapi.PriorityNormal || PriorityHigh != httpapi.PriorityHigh {
		t.Fatalf("priority constants drifted: queue %d/%d/%d, httpapi %d/%d/%d",
			PriorityLow, PriorityNormal, PriorityHigh,
			httpapi.PriorityLow, httpapi.PriorityNormal, httpapi.PriorityHigh)
	}
}

func TestOpenQueueDoesNotReleaseRunningJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	first, err := OpenQueue(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := first.Enqueue(ctx, digestA, "drycc/app", "t1", PriorityNormal); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Claim(ctx, 1); err != nil {
		t.Fatal(err)
	}

	// A second process that only enqueues must not release the running job.
	second, err := OpenQueue(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()
	if jobs, err := second.Claim(ctx, 1); err != nil || len(jobs) != 0 {
		t.Fatalf("second opener claimed %d jobs (err %v), want none", len(jobs), err)
	}
	_ = first.Close()
}

func TestTwoTagsForOneDigestKeepSeparateRows(t *testing.T) {
	q, _ := testQueue(t)
	ctx := context.Background()
	for _, tag := range []string{"v1", "latest"} {
		if err := q.EnqueueJob(ctx, Job{
			Kind: KindManifest, Digest: digestA, Repo: "drycc/app", Target: "t1", Tag: tag,
		}, PriorityNormal); err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := q.Claim(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	tags := map[string]bool{}
	for _, job := range jobs {
		tags[job.Tag] = true
	}
	if len(jobs) != 2 || !tags["v1"] || !tags["latest"] {
		t.Fatalf("jobs = %+v, want one row per tag", jobs)
	}
}

func TestDeadJobIsRevivedByEnqueue(t *testing.T) {
	q, now := testQueue(t)
	ctx := context.Background()
	if err := q.Enqueue(ctx, digestA, "drycc/app", "t1", PriorityNormal); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < MaxAttempts; attempt++ {
		jobs, err := q.Claim(ctx, 1)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claim %d: %v %d", attempt, err, len(jobs))
		}
		if err := q.Fail(ctx, jobs[0], errors.New("boom")); err != nil {
			t.Fatal(err)
		}
		*now = now.Add(2 * time.Hour)
	}
	rows, _ := q.Status(ctx, digestA)
	if len(rows) != 1 || rows[0].Status != StatusDead {
		t.Fatalf("rows = %+v, want one dead row", rows)
	}
	// A new trigger revives it and keeps the original repository.
	if err := q.Enqueue(ctx, digestA, "drycc/other", "t1", PriorityHigh); err != nil {
		t.Fatal(err)
	}
	rows, _ = q.Status(ctx, digestA)
	if len(rows) != 1 || rows[0].Status != StatusPending || rows[0].Attempts != 0 || rows[0].Repo != "drycc/app" {
		t.Fatalf("revived rows = %+v", rows)
	}
	if jobs, _ := q.Claim(ctx, 1); len(jobs) != 1 {
		t.Fatal("revived job is not claimable")
	}
}

// The published image runs signpostd and syncd as different users of one
// group, so the queue and its WAL side files must be group-writable.
func TestOpenQueueGroupWritable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	q, err := OpenQueue(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if mode := info.Mode().Perm(); mode&0o060 != 0o060 {
			t.Errorf("%s mode = %o, want group writable", name, mode)
		}
	}
}
