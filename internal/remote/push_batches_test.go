package remote

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/usuario/sessions/internal/store"
)

func syncRows(ctx context.Context, db conn, rows []store.ExportRow, opts Options) (Stats, error) {
	return syncBatches(ctx, db, rows, opts, func(write func(conn) error) error { return write(db) })
}

func TestInterruptedPushResumesFromCommittedBatch(t *testing.T) {
	db := ownershipDB(t)
	ctx := context.Background()
	opts := testOpts("machine-a", true)
	gone := pushFixture()
	gone.ID = "absent-after-refresh"
	if _, err := syncRows(ctx, db, []store.ExportRow{gone}, opts); err != nil {
		t.Fatal(err)
	}

	rows := make([]store.ExportRow, maxPushRows+4)
	verified := make(map[string]int)
	for i := range rows {
		rows[i] = pushFixture()
		rows[i].ID = fmt.Sprintf("session-%02d", i)
	}
	// Empty rows with a valid revision are also part of the checkpoint.
	rows[0].Turns = nil
	var checkpoints [][2]int
	opts.Progress = func(done, pending int) {
		checkpoints = append(checkpoints, [2]int{done, pending})
		if owned := sqlCount(t, db.db, "session_machines"); owned < done {
			t.Fatalf("progress reported %d uploads before ownership was committed", done)
		}
	}
	opts.Verify = func(row store.ExportRow) bool {
		verified[row.ID]++
		return true
	}
	calls := 0
	interrupted := errors.New("test connection closed between batches")
	stats, err := syncBatches(ctx, db, rows, opts, func(write func(conn) error) error {
		calls++
		if calls == 2 {
			return interrupted
		}
		return write(db)
	})
	if !errors.Is(err, interrupted) || stats.Uploaded != maxPushRows {
		t.Fatalf("stats=%+v error=%v", stats, err)
	}
	if n := sqlCount(t, db.db, "sessions"); n != maxPushRows+1 {
		t.Fatalf("sessions=%d; committed batch and the old row must remain", n)
	}
	if n := sqlCount(t, db.db, "session_machines"); n != maxPushRows+1 {
		t.Fatalf("ownership=%d; every committed row must be owned", n)
	}

	if len(checkpoints) != 1 || checkpoints[0] != [2]int{maxPushRows, maxPushRows + 4} {
		t.Fatalf("initial checkpoints: %v", checkpoints)
	}
	clear(verified)
	stats, err = syncRows(ctx, db, rows, opts)
	if err != nil || stats.Uploaded != 4 || stats.Deleted != 1 || len(verified) != 4 {
		t.Fatalf("resume stats=%+v error=%v verified=%v", stats, err, verified)
	}
	if len(checkpoints) != 2 || checkpoints[1] != [2]int{4, 4} {
		t.Fatalf("resume checkpoints: %v", checkpoints)
	}
	for _, row := range rows[:maxPushRows] {
		if verified[row.ID] != 0 {
			t.Fatalf("re-verified committed row %s", row.ID)
		}
	}
}

func TestConcurrentChangeDefersCleanup(t *testing.T) {
	db := ownershipDB(t)
	ctx := context.Background()
	opts := testOpts("machine-a", true)
	gone, keep := pushFixture(), pushFixture()
	gone.ID = "absent-after-refresh"
	if _, err := syncRows(ctx, db, []store.ExportRow{gone, keep}, opts); err != nil {
		t.Fatal(err)
	}
	stats, err := syncBatches(ctx, db, []store.ExportRow{keep}, opts, func(write func(conn) error) error {
		if _, err := db.Exec(ctx, "UPDATE sessions SET revision=$1 WHERE id=$2", "other writer", keep.ID); err != nil {
			return err
		}
		return write(db)
	})
	if !errors.Is(err, errSnapshotChanged) || stats.Deleted != 0 {
		t.Fatalf("stats=%+v error=%v", stats, err)
	}
	if n := sqlCount(t, db.db, "sessions"); n != 2 {
		t.Fatalf("sessions=%d; concurrent updates must defer cleanup", n)
	}
}

func TestBatchDoesNotReplaceConcurrentRevision(t *testing.T) {
	db := ownershipDB(t)
	ctx := context.Background()
	opts := testOpts("machine-a", true)
	local := pushFixture()
	if _, err := syncRows(ctx, db, []store.ExportRow{local}, opts); err != nil {
		t.Fatal(err)
	}
	local.Revision = "pending"
	stats, err := syncBatches(ctx, db, []store.ExportRow{local}, opts, func(write func(conn) error) error {
		if _, err := db.Exec(ctx, "UPDATE sessions SET revision=$1 WHERE id=$2", "concurrent", local.ID); err != nil {
			return err
		}
		return write(db)
	})
	if !errors.Is(err, errSnapshotChanged) || stats.Uploaded != 0 {
		t.Fatalf("stats=%+v error=%v", stats, err)
	}
	var revision string
	if err := db.db.QueryRow("SELECT revision FROM sessions WHERE id=?", local.ID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if revision != "concurrent" {
		t.Fatalf("concurrent revision overwritten: %q", revision)
	}
}

func TestDuplicateCopiesUseNewestRevision(t *testing.T) {
	db := ownershipDB(t)
	opts := testOpts("machine-a", true)
	old, latest := pushFixture(), pushFixture()
	oldTime, newTime := "2026-12-01T16:00:00Z", "2026-12-01T17:00:00Z"
	old.UpdatedAt, latest.UpdatedAt = &oldTime, &newTime
	old.Path, latest.Path = "/store/old", "/store/latest"
	old.Revision, latest.Revision = "old", "latest"

	state := pushAndRecord(t, db, []store.ExportRow{latest, old}, opts)
	if len(state.Remote) != 1 || state.Remote[0].Revision != "latest" {
		t.Fatalf("wrong copy stored: %+v", state.Remote)
	}
	if pending := state.Pending([]store.ExportRow{old, latest}, opts, testBinary, testDatabase); pending != "" {
		t.Fatalf("reordering duplicate copies triggered push: %q", pending)
	}
}

func TestCompleteTranscriptWinsAtSameRevision(t *testing.T) {
	db := ownershipDB(t)
	full, empty := pushFixture(), pushFixture()
	empty.Turns, empty.Body = nil, ""
	a, b := testOpts("machine-a", true), testOpts("machine-b", true)
	state := pushAndRecord(t, db, []store.ExportRow{empty}, a)
	if state.Pending([]store.ExportRow{full}, a, testBinary, testDatabase) == "" {
		t.Fatal("cached empty copy masked newly available turns")
	}
	repaired, err := syncRows(context.Background(), db, []store.ExportRow{full}, a)
	if err != nil || repaired.Uploaded != 1 {
		t.Fatalf("repair failed: %+v %v", repaired, err)
	}
	other, err := syncRows(context.Background(), db, []store.ExportRow{empty}, b)
	if err != nil || other.Uploaded != 0 || len(other.Remote) != 1 || !other.Remote[0].HasTurns || !other.Remote[0].Owned {
		t.Fatalf("empty copy displaced a complete chat or failed to claim it: %+v %v", other, err)
	}
}
