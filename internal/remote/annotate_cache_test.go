package remote

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/usuario/sessions/internal/model"
	"github.com/usuario/sessions/internal/store"
)

func TestCachedAnnotationStoresHashesAndInvalidatesOnInputChanges(t *testing.T) {
	ctx := context.Background()
	row := pushFixture()
	row.Title = "private stored title"
	row.Turns[0].Text = "private cleaned transcript"
	rows := []store.ExportRow{row}
	cache, _, err := AnnotateCached(ctx, rows, "machine-a", nil, nil)
	if err != nil || len(cache) != 1 || rows[0].Card == "" {
		t.Fatalf("initial annotation failed: entries=%d error=%v", len(cache), err)
	}
	expected := rows[0]
	filename := filepath.Join(t.TempDir(), "push-state.json")
	state := NewPushState(testOpts("machine-a", true), testBinary, testDatabase, Stats{}, time.Now())
	state.DigestCache = cache
	if err := SaveState(filename, state); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{row.Title, row.Turns[0].Text, expected.Card} {
		if strings.Contains(string(raw), value) {
			t.Fatal("the saved cache contains transcript text")
		}
	}
	stored, err := LoadState(filename)
	if err != nil {
		t.Fatal(err)
	}

	rows[0] = row
	_, materialize, err := AnnotateCached(ctx, rows, "machine-a", nil, stored.DigestCache)
	if err != nil || rows[0].Card != "" || rows[0].Title != row.Title || rows[0].Digest != expected.Digest {
		t.Fatalf("unchanged input failed to hit cache: %+v error=%v", rows[0], err)
	}
	got := materialize(materialize(rows[0]))
	if got.Card != expected.Card || got.Title != expected.Title || got.Digest != expected.Digest {
		t.Fatalf("materialization changed the result: %+v", got)
	}

	// This role does not affect card content. Its text still belongs to the input
	// and must invalidate the cached result even if the resulting digest matches.
	rows[0] = row
	rows[0].Turns = append(slices.Clone(row.Turns), model.Turn{Role: "tool", Text: "changed ignored turn"})
	if _, _, err := AnnotateCached(ctx, rows, "machine-a", nil, stored.DigestCache); err != nil || rows[0].Card == "" {
		t.Fatalf("changed input reused stale cache: %+v error=%v", rows[0], err)
	}
}

func TestCachedRowsMaterializeBeforeWritesAndVerification(t *testing.T) {
	for _, repair := range []bool{false, true} {
		name := "upload"
		if repair {
			name = "repair"
		}
		t.Run(name, func(t *testing.T) {
			db := ownershipDB(t)
			ctx := context.Background()
			opts := testOpts("machine-a", true)
			row := pushFixture()
			row.Title = "old indexed title"
			rows := []store.ExportRow{row}
			cache, _, err := AnnotateCached(ctx, rows, opts.Machine, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			expected := rows[0]
			if repair {
				stale := expected
				stale.Card, stale.Title, stale.Digest = "old card", "old title", "old digest"
				if _, err := syncRows(ctx, db, []store.ExportRow{stale}, opts); err != nil {
					t.Fatal(err)
				}
			}
			rows[0] = row
			_, opts.Materialize, err = AnnotateCached(ctx, rows, opts.Machine, nil, cache)
			if err != nil || rows[0].Card != "" {
				t.Fatalf("cache miss before test: %v", err)
			}

			var reject bool
			checks := 0
			opts.Verify = func(row store.ExportRow) bool {
				checks++
				if row.Title != expected.Title || row.Card != expected.Card || row.Digest != expected.Digest {
					t.Fatal("verification received stale or incomplete output")
				}
				return !reject
			}
			if repair {
				// A missing local row would ordinarily be deleted.
				gone := pushFixture()
				gone.ID = "absent"
				if err := upsert(ctx, db, gone, opts.Machine, opts.Fingerprint, opts.Owner, ""); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(ctx, addOwnershipSQL, gone.Source, gone.ID, opts.Machine); err != nil {
					t.Fatal(err)
				}
				reject = true
				stats, err := syncRows(ctx, db, rows, opts)
				if err != nil || stats.Failed != 1 || stats.CardsUpdated != 0 || stats.Deleted != 0 {
					t.Fatalf("verification failed to block rewrite and cleanup: %+v error=%v", stats, err)
				}
				state := NewPushState(opts, testBinary, testDatabase, stats, time.Now())
				if pending := state.Pending(rows, opts, testBinary, testDatabase); pending != "" || state.StillFailing(rows) != 1 {
					t.Fatalf("failed card triggered another push: %q", pending)
				}
				updated := slices.Clone(rows)
				updated[0].Digest = "new digest at the same revision"
				if pending := state.Pending(updated, opts, testBinary, testDatabase); pending != "cards changed" || state.StillFailing(updated) != 0 {
					t.Fatalf("a new card did not become eligible: %q", pending)
				}
				updated[0].Digest = rows[0].Digest
				updated[0].CardInputHash = "new mapping with unchanged digest"
				if pending := state.Pending(updated, opts, testBinary, testDatabase); pending != "cards changed" || state.StillFailing(updated) != 0 {
					t.Fatalf("corrected card inputs did not trigger a retry: %q", pending)
				}
				checks = 0
				opts.Verify = func(store.ExportRow) bool {
					t.Fatal("card-only repair rechecked an unchanged transcript")
					return false
				}
				opts.VerifyCard = func(title, card string) bool {
					checks++
					return title == expected.Title && card == expected.Card
				}
			}
			stats, err := syncRows(ctx, db, rows, opts)
			if err != nil || (repair && stats.CardsUpdated != 1) || (!repair && stats.Uploaded != 1) || checks == 0 {
				t.Fatalf("write failed: %+v checks=%d error=%v", stats, checks, err)
			}
			var title, card, digest string
			if err := db.db.QueryRow("SELECT title, card, digest FROM sessions WHERE id=?", row.ID).Scan(&title, &card, &digest); err != nil {
				t.Fatal(err)
			}
			if title != expected.Title || card != expected.Card || digest != expected.Digest {
				t.Fatalf("wrong saved content: %q %q %q", title, card, digest)
			}
			checks = 0
			if _, err := syncRows(ctx, db, rows, opts); err != nil || checks != 0 {
				t.Fatalf("unchanged row was verified again: checks=%d error=%v", checks, err)
			}
		})
	}
}

func BenchmarkAnnotationCached(b *testing.B) {
	ctx := context.Background()
	row := pushFixture()
	row.Turns = append(row.Turns, model.Turn{
		Role: "assistant",
		Text: strings.Repeat("We decided to reuse the previous result. Merged https://github.com/acme/example/pull/42.\n", 350),
	})
	warm := []store.ExportRow{row}
	cache, _, err := AnnotateCached(ctx, warm, "machine-a", nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("cold", func(b *testing.B) {
		for b.Loop() {
			row := []store.ExportRow{row}
			Annotate(row, "machine-a", nil)
		}
	})
	b.Run("warm", func(b *testing.B) {
		for b.Loop() {
			row := []store.ExportRow{row}
			if _, _, err := AnnotateCached(ctx, row, "machine-a", nil, cache); err != nil {
				b.Fatal(err)
			}
		}
	})
}
