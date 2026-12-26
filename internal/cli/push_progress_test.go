package cli

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/usuario/sessions/internal/remote"
)

func TestProgressExtendsUploadUntilStalled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resets := 0
		ctx, progress, stop := uploadContext(func() { resets++ })
		defer stop()
		time.Sleep(uploadIdleTimeout - time.Second)
		progress()
		time.Sleep(uploadIdleTimeout - time.Second)
		if ctx.Err() != nil || resets != 2 {
			t.Fatalf("active upload timed out or watchdog missed progress: %v, %d resets", ctx.Err(), resets)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if ctx.Err() == nil {
			t.Fatal("stalled upload kept running")
		}
	})
}

func TestIncompletePushClearedOnlyAfterStateSaved(t *testing.T) {
	dir := t.TempDir()
	if incompletePush(dir) {
		t.Fatal("unexpected incomplete push")
	}
	if err := writeStamp(filepath.Join(dir, incompletePushName), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(pushStatePath(dir), 0700); err != nil {
		t.Fatal(err)
	}
	state := remote.NewPushState(remote.Options{}, "test", "db", remote.Stats{}, time.Now())
	if err := saveCompletedPush(dir, state); err == nil || !incompletePush(dir) {
		t.Fatal("a failed cache write must force the next push to connect")
	}
	if err := os.Remove(pushStatePath(dir)); err != nil {
		t.Fatal(err)
	}
	if err := saveCompletedPush(dir, state); err != nil || incompletePush(dir) {
		t.Fatalf("completed push did not clear the marker: %v", err)
	}
	if _, err := remote.LoadState(pushStatePath(dir)); err != nil {
		t.Fatal(err)
	}
}
