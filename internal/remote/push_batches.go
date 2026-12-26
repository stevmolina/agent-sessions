package remote

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/usuario/sessions/internal/store"
)

const (
	maxPushRows  = 100
	maxPushBytes = 4 << 20 // Body + turns. A larger session gets its own transaction.
)

type preparedRow struct {
	row      Row
	previous Row
	existed  bool
	args     []any
	repos    []string
}

func indexRows(rows []Row) map[string]Row {
	result := make(map[string]Row, len(rows))
	for _, row := range rows {
		result[key(row)] = row
	}
	return result
}

func sameContent(a, b Row) bool {
	return a.Revision == b.Revision && a.Fingerprint == b.Fingerprint && a.HasTurns == b.HasTurns
}

// Copies of the same source session can be present at different local paths.
// Use the most recent copy consistently in the upload plan and saved-state check.
func snapshotRows(rows []store.ExportRow, fingerprint string) ([]Row, map[string]store.ExportRow) {
	all := make([]Row, 0, len(rows))
	byKey := make(map[string]store.ExportRow, len(rows))
	positions := make(map[string]int, len(rows))
	for _, row := range rows {
		item := Row{Source: row.Source, ID: row.ID, Revision: row.Revision, Fingerprint: fingerprint, HasTurns: len(row.Turns) > 0}
		k := key(item)
		if pos, exists := positions[k]; exists {
			if !preferCopy(row, byKey[k]) {
				continue
			}
			all[pos] = item
		} else {
			positions[k] = len(all)
			all = append(all, item)
		}
		byKey[k] = row
	}
	return all, byKey
}

func preferCopy(candidate, previous store.ExportRow) bool {
	a, _ := parseTime(candidate.UpdatedAt).(time.Time)
	b, _ := parseTime(previous.UpdatedAt).(time.Time)
	if !a.Equal(b) {
		return a.After(b)
	}
	if len(candidate.Turns) != len(previous.Turns) {
		return len(candidate.Turns) > len(previous.Turns)
	}
	return candidate.Path < previous.Path
}

// syncBatches commits a few verified rows at a time. The server's stored
// revisions are the checkpoint, so losing the response or timing out after
// some commits does not require uploading the completed batches again.
func syncBatches(ctx context.Context, db conn, rows []store.ExportRow, opts Options, transaction func(func(conn) error) error) (Stats, error) {
	if opts.Owner == "" {
		return Stats{}, errNoOwner
	}
	remoteRows, err := loadRemote(ctx, db, afterStateSQL, opts.Machine)
	if err != nil {
		return Stats{}, err
	}
	all, byKey := snapshotRows(rows, opts.Fingerprint)
	prevRows := indexRows(remoteRows)
	var pending []Row
	for _, item := range all {
		if prev, ok := prevRows[key(item)]; !ok || !storedMatches(item, prev) {
			pending = append(pending, item)
		}
	}
	var stats Stats
	batch := make([]preparedRow, 0, maxPushRows)
	batchBytes := 0
	uploaded := make(map[string]bool)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		var committed []Row
		if err := transaction(func(tx conn) error {
			var err error
			committed, err = writeBatch(ctx, tx, batch, opts)
			return err
		}); err != nil {
			return err
		}
		for _, item := range committed {
			uploaded[key(item)] = true
		}
		stats.Uploaded += len(committed)
		if opts.Progress != nil {
			opts.Progress(stats.Uploaded, len(pending))
		}
		clear(batch)
		batch = batch[:0]
		batchBytes = 0
		return nil
	}
	failed := make(map[string]bool)
	for _, item := range pending {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		row := byKey[key(item)]
		if opts.Materialize != nil {
			row = opts.Materialize(row)
			byKey[key(item)] = row
		}
		if opts.Verify != nil && !opts.Verify(row) {
			failed[key(item)] = true
			item.Digest, item.FailedInputHash = row.Digest, row.CardInputHash
			stats.FailedRows = append(stats.FailedRows, item)
			stats.SkippedPaths = append(stats.SkippedPaths, row.Path)
			stats.Failed++
			continue
		}
		var repos []string
		if opts.Repos != nil {
			repos = mergeRepos(nil, opts.Repos(row, true))
		}
		args, err := upsertArgs(row, opts.Machine, opts.Fingerprint, opts.Owner, brainOf(opts.Brains, row), repos)
		if err != nil {
			return stats, err
		}
		n := len(row.Body) + len(args[upsertTurnsArg].([]byte))
		if batchBytes+n > maxPushBytes {
			if err := flush(); err != nil {
				return stats, err
			}
		}
		previous, existed := prevRows[key(item)]
		batch = append(batch, preparedRow{row: item, previous: previous, existed: existed, args: args, repos: repos})
		batchBytes += n
		if len(batch) >= maxPushRows || batchBytes >= maxPushBytes {
			if err := flush(); err != nil {
				return stats, err
			}
		}
	}
	if err := flush(); err != nil {
		return stats, err
	}
	local := make([]Row, 0, len(all))
	for _, item := range all {
		if !failed[key(item)] {
			local = append(local, item)
		}
	}
	return reconcileSnapshot(ctx, opts, all, local, byKey, prevRows, uploaded, stats, transaction)
}

// A batch only refreshes the keys it will write. PostgreSQL can use the
// composite primary key to find these rows without re-reading the snapshot.
func writeBatch(ctx context.Context, tx conn, batch []preparedRow, opts Options) ([]Row, error) {
	var tuples []string
	args := []any{opts.Machine}
	for _, item := range batch {
		tuples = append(tuples, fmt.Sprintf("($%d, $%d)", len(args)+1, len(args)+2))
		args = append(args, item.row.Source, item.row.ID)
	}
	query := afterStateSQL + " WHERE (s.source, s.id) IN (VALUES " + strings.Join(tuples, ",") + ")"
	current, err := loadRemote(ctx, tx, query, args...)
	if err != nil {
		return nil, err
	}
	prevRows := indexRows(current)
	var uploaded []Row
	var upserts, adds [][]any
	for _, item := range batch {
		prev, ok := prevRows[key(item.row)]
		if !ok || !storedMatches(item.row, prev) {
			if ok != item.existed || (ok && !sameContent(item.previous, prev)) {
				return nil, errSnapshotChanged
			}
			if opts.Repos != nil {
				item.args[upsertReposArg] = mergeRepos(prev.Repos, item.repos)
			}
			upserts = append(upserts, item.args)
			uploaded = append(uploaded, item.row)
		}
		if !prev.Owned {
			adds = append(adds, []any{item.row.Source, item.row.ID, opts.Machine})
		}
	}
	if _, err := execAll(ctx, tx, "upsert", upsertSQL, upserts, upsertChunk); err != nil {
		return nil, err
	}
	if _, err := execAll(ctx, tx, "ownership", addOwnershipSQL, adds, ownershipChunk); err != nil {
		return nil, err
	}
	return uploaded, nil
}

// A concurrent push can change what still needs to be uploaded or tagged.
// Re-check under the same lock used for cleanup, so a stale plan can never
// remove rows. A subsequent push will use the fresh committed server state.
var errSnapshotChanged = errors.New("remote sessions changed during push, retry sync")

type repoPlan struct {
	tags []string
	full bool
}

func reconcileSnapshot(ctx context.Context, opts Options, all, local []Row, byKey map[string]store.ExportRow, prevRows map[string]Row, uploaded map[string]bool, stats Stats, transaction func(func(conn) error) error) (Stats, error) {
	// Verify planned card-only writes before taking the shared lock. If a
	// concurrent writer introduces a new drift repair, retry with fresh metadata.
	checkCard := opts.Verify
	if opts.VerifyCard != nil {
		checkCard = func(row store.ExportRow) bool { return opts.VerifyCard(row.Title, row.Card) }
	}
	verifiedCards := make(map[string]bool)
	prepareCards := opts.Materialize != nil || checkCard != nil
	if prepareCards {
		eligible := local[:0]
		for _, item := range local {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			k := key(item)
			row := byKey[k]
			if prev, ok := prevRows[k]; ok && !uploaded[k] && cardNeedsUpdate(prev, row, opts) {
				if opts.Materialize != nil {
					row = opts.Materialize(row)
					byKey[k] = row
				}
				if checkCard != nil && !checkCard(row) {
					item.Digest, item.FailedInputHash = row.Digest, row.CardInputHash
					stats.FailedRows = append(stats.FailedRows, item)
					stats.SkippedPaths = append(stats.SkippedPaths, row.Path)
					stats.Failed++
					continue
				}
				verifiedCards[k] = true
			}
			eligible = append(eligible, item)
		}
		local = eligible
	}
	var tags map[string]repoPlan
	if opts.Repos != nil {
		tags = make(map[string]repoPlan, len(local))
		for _, item := range local {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			k := key(item)
			remote := prevRows[k]
			if uploaded[k] || (remote.Owner != "" && remote.Owner != opts.Owner) {
				continue
			}
			full := !remote.ReposKnown
			tags[k] = repoPlan{tags: opts.Repos(byKey[k], full), full: full}
		}
		opts.Repos = func(row store.ExportRow, _ bool) []string {
			return tags[key(Row{Source: row.Source, ID: row.ID})].tags
		}
	}
	var result Stats
	err := transaction(func(tx conn) error {
		current, err := loadRemote(ctx, tx, afterStateSQL, opts.Machine)
		if err != nil {
			return err
		}
		byRemoteKey := indexRows(current)
		for _, item := range local {
			k := key(item)
			prev, ok := byRemoteKey[k]
			if !ok || !storedMatches(item, prev) {
				return errSnapshotChanged
			}
			if prepareCards &&
				!uploaded[k] && cardNeedsUpdate(prev, byKey[k], opts) && !verifiedCards[k] {
				return errSnapshotChanged
			}
			if tags != nil && !uploaded[k] && (prev.Owner == "" || prev.Owner == opts.Owner) {
				plan, ok := tags[k]
				if !ok || (!prev.ReposKnown && !plan.full) {
					return errSnapshotChanged
				}
			}
		}
		result, err = finishSnapshot(ctx, tx, opts, all, local, current, byKey, uploaded, stats)
		return err
	})
	if err != nil {
		return stats, err
	}
	return result, nil
}
