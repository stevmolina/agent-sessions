package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/usuario/sessions/internal/brainmap"
	"github.com/usuario/sessions/internal/clean"
	"github.com/usuario/sessions/internal/config"
	"github.com/usuario/sessions/internal/health"
	"github.com/usuario/sessions/internal/importer"
	"github.com/usuario/sessions/internal/indexer"
	"github.com/usuario/sessions/internal/mcpserver"
	"github.com/usuario/sessions/internal/model"
	"github.com/usuario/sessions/internal/pushlock"
	"github.com/usuario/sessions/internal/remote"
	"github.com/usuario/sessions/internal/repotag"
	"github.com/usuario/sessions/internal/source"
	"github.com/usuario/sessions/internal/store"
	"github.com/usuario/sessions/internal/transcript"
	"github.com/usuario/sessions/internal/version"
)

const commands = "{index,search,show,push,import,health,backfill-cards,version,mcp}"

const help = `usage: sessions [-h] ` + commands + ` ...

Search Cursor, Claude Code, Codex, and T3 Code transcripts in place, plus
conversations imported from ChatGPT, Claude.ai and Grok exports.

index and search redact secrets before writing the local index. Transcript
files on disk are not modified. show prints the raw file. push uploads the
cleaned index. search --remote and show --remote read that upload.

positional arguments:
  ` + commands + `
    index              Walk transcript roots and refresh the SQLite index.
    search             Reindex stale sources, then FTS search.
    show               Print human turns for a session id or locator.
    push               Refresh, then upsert cleaned sessions to Postgres.
    import             Add conversations from ChatGPT, Claude.ai or Grok
                       export zips.
    health             Show each machine's last push and flag problems.
    version            Print the build version.
    mcp                Serve the public pages. The MCP tools moved to
                       Agent Brain (https://brain.mcpbox.dev/mcp); /mcp
                       answers 410 Gone with that address.

options:
  -h, --help           show this help message and exit

push options:
  --trigger            Start a push in the background and return at once.
                       Agent hooks call this when a turn ends. Only one push
                       runs per machine, and at most one starts per 15
                       minutes. A request made during a push or sooner than
                       that waits for the next run (the 15 minute timer, or a
                       later trigger).

push connects to the database only when the local index changed since the last
successful push (~/.cache/sessions/push-state.json), or every 6 hours to write
a heartbeat.

push needs SESSIONS_OWNER (your WorkOS user id; env, else Doppler project
sessions). Each session is filed under a brain by its folder, using
~/.agents/sessions/brains.json, else $SESSIONS_BRAINS_FILE, else
~/.config/sessions/brains.json, when present. Each session is also tagged with
the GitHub repos it belongs to (its checkout, and repos its commands touched).

import options:
  sessions import FILE.zip... [--push]
                       The format is detected from the zip. Conversations are
                       stored under $SESSIONS_IMPORTS_ROOT (default
                       ~/.local/share/sessions/imports) and indexed, redacted
                       and uploaded like any other session. Importing the same
                       export again updates in place.
  --push               Push right after importing.

health options:
  --expect A,B         Machines that should be pushing, even if none of their
                       pushes ever reached the database. Default:
                       $SESSIONS_EXPECTED_MACHINES.
  --max-age DURATION   Flag a machine with no successful push for this long
                       (default 24h).
  --notify-slack ID    Post to this Slack channel when a machine turns bad or
                       recovers. Uses SLACK_BOT_TOKEN, else Doppler
                       claudito/prd. Exits 0 unless posting fails.
  --state PATH         Where --notify-slack remembers what it announced
                       (default ~/.cache/sessions/health-alert.json).

search options:
  --source cursor|claude|codex|t3code|chatgpt|claude-ai|grok|grok-cli|antigravity|muse
                       Where the conversation was opened. Literal; does not
                       rewrite a native hit to its T3 twin.
  --provider cursor|claude|codex|grok|opencode
                       Which coding agent executed it. Direct Codex and a T3
                       thread run by Codex both match --provider codex.
  --cwd PATH           Restrict to this working directory or a subdirectory.
                       With --remote, any folder containing this text matches.
  --repo OWNER/NAME    With --remote: chats tagged with this GitHub repo. A
                       bare name such as pokebots matches any owner.
  --machine HOST       With --remote: chats pushed from this machine.
  --limit N            Max results (default 20), applied after duplicate collapse.
  --all-copies         Keep exact T3/native duplicates instead of collapsing.
  --remote             Query the Postgres copy instead of the local index.

show options:
  --remote             Print cleaned turns stored in Postgres.

source is the entry point. provider is the agent. A T3 thread run by Codex is
source=t3code provider=codex. Default search collapses exact T3/native twins
and prefers the T3 row. --source stays literal. show accepts source:id or a
t3code:// locator.
`

func Main(args []string, out, errOut io.Writer) int {
	if len(args) == 0 {
		return usage(errOut, "the following arguments are required: command")
	}
	if args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(out, help)
		return 0
	}
	switch args[0] {
	case "index":
		if len(args) > 1 {
			return usage(errOut, "unrecognized arguments: "+strings.Join(args[1:], " "))
		}
		return index(out, errOut)
	case "search":
		return search(args[1:], out, errOut)
	case "show":
		return show(args[1:], out, errOut)
	case "mcp":
		if len(args) > 1 {
			return usage(errOut, "unrecognized arguments: "+strings.Join(args[1:], " "))
		}
		if err := mcpserver.Run(); err != nil {
			return fail(errOut, err)
		}
		return 0
	case "push":
		switch {
		case len(args) == 1:
			return pushLocked(out, errOut)
		case len(args) == 2 && args[1] == "--trigger":
			return pushTrigger(errOut)
		default:
			return usage(errOut, "unrecognized arguments: "+strings.Join(args[1:], " "))
		}
	case "import":
		return importCmd(args[1:], out, errOut)
	case "health":
		return healthCmd(args[1:], out, errOut)
	case "backfill-cards":
		return backfillCmd(args[1:], out, errOut)
	case "version":
		if len(args) > 1 {
			return usage(errOut, "unrecognized arguments: "+strings.Join(args[1:], " "))
		}
		fmt.Fprintln(out, version.String())
		return 0
	default:
		return usage(errOut, "argument command: invalid choice: '"+args[0]+"' (choose from 'index', 'search', 'show', 'push', 'import', 'health', 'backfill-cards', 'version', 'mcp')")
	}
}
func usage(w io.Writer, msg string) int {
	fmt.Fprintln(w, "usage: sessions [-h] "+commands+" ...")
	fmt.Fprintln(w, "sessions: error: "+msg)
	return 2
}
func openIndex() (*sql.DB, indexer.Cleaner, error) {
	db, err := store.Open(config.IndexPath())
	if err != nil {
		return nil, nil, err
	}
	cleaner, err := clean.Load(context.Background())
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return db, cleaner, nil
}
func index(out, errOut io.Writer) int {
	db, cleaner, err := openIndex()
	if err != nil {
		return fail(errOut, err)
	}
	defer db.Close()
	warnSecretsOverride(errOut)
	stats, err := indexer.Refresh(db, cleaner)
	if err != nil {
		return fail(errOut, err)
	}
	printStats(errOut, stats)
	return statsCode(stats)
}
func search(args []string, out, errOut io.Writer) int {
	var query []string
	sourceFilter, provider, cwd, repo, machine := "", "", "", "", ""
	limit := 20
	allCopies := false
	remoteSearch := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--source":
			i++
			if i >= len(args) {
				return usage(errOut, "argument --source: expected one argument")
			}
			sourceFilter = args[i]
			if !source.ValidSource(sourceFilter) {
				return usage(errOut, "argument --source: invalid choice: '"+sourceFilter+"' (choose from '"+strings.Join(source.KnownSources(), "', '")+"')")
			}
		case "--provider":
			i++
			if i >= len(args) {
				return usage(errOut, "argument --provider: expected one argument")
			}
			parsed, ok := source.ParseProvider(args[i])
			if !ok {
				return usage(errOut, "argument --provider: invalid choice: '"+args[i]+"' (choose from 'cursor', 'claude', 'codex', 'grok', 'opencode')")
			}
			provider = parsed
		case "--cwd":
			i++
			if i >= len(args) {
				return usage(errOut, "argument --cwd: expected one argument")
			}
			cwd = args[i]
		case "--repo":
			i++
			if i >= len(args) {
				return usage(errOut, "argument --repo: expected one argument")
			}
			repo = args[i]
		case "--machine":
			i++
			if i >= len(args) {
				return usage(errOut, "argument --machine: expected one argument")
			}
			machine = args[i]
		case "--limit":
			i++
			if i >= len(args) {
				return usage(errOut, "argument --limit: expected one argument")
			}
			var e error
			limit, e = strconv.Atoi(args[i])
			if e != nil {
				return usage(errOut, "argument --limit: invalid int value: '"+args[i]+"'")
			}
		case "--all-copies":
			allCopies = true
		case "--remote":
			remoteSearch = true
		default:
			if strings.HasPrefix(args[i], "--") {
				return usage(errOut, "unrecognized arguments: "+args[i])
			}
			query = append(query, args[i])
		}
	}
	if len(query) == 0 {
		return usage(errOut, "the following arguments are required: query")
	}
	if remoteSearch {
		return searchRemote(strings.Join(query, " "), remote.Filter{Source: sourceFilter, Provider: provider, CWD: cwd, Repo: repo, Machine: machine}, limit, out, errOut)
	}
	if repo != "" || machine != "" {
		return usage(errOut, "--repo and --machine search the shared database: add --remote")
	}
	db, cleaner, err := openIndex()
	if err != nil {
		return fail(errOut, err)
	}
	defer db.Close()
	warnSecretsOverride(errOut)
	stats, err := indexer.Refresh(db, cleaner)
	if err != nil {
		return fail(errOut, err)
	}
	printStats(errOut, stats)
	if code := statsCode(stats); code != 0 {
		return code
	}
	hits, err := store.SearchOptsQuery(db, store.SearchOpts{
		Query:     strings.Join(query, " "),
		Source:    sourceFilter,
		Provider:  provider,
		CWD:       cwd,
		Limit:     limit,
		AllCopies: allCopies,
	})
	if err != nil {
		return fail(errOut, err)
	}
	if len(hits) == 0 {
		fmt.Fprintln(out, "no matches")
		return 0
	}
	for _, h := range hits {
		date := value(h.StartedAt)
		if date == "" {
			date = value(h.UpdatedAt)
		}
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", h.ID, h.Source, date, value(h.CWD))
		if h.Source != h.Provider && h.Provider != "" {
			fmt.Fprintln(out, "  provider: "+h.Provider)
		}
		if h.Title != "" {
			fmt.Fprintln(out, "  title: "+h.Title)
		}
		fmt.Fprintln(out, "  snippet: "+strings.Join(strings.Fields(h.Snippet), " "))
		fmt.Fprintln(out, "  path: "+h.Path)
	}
	return 0
}
func show(args []string, out, errOut io.Writer) int {
	remoteShow := false
	var id string
	for _, arg := range args {
		switch arg {
		case "--remote":
			remoteShow = true
		default:
			if strings.HasPrefix(arg, "--") || id != "" {
				return usage(errOut, "unrecognized arguments: "+arg)
			}
			id = arg
		}
	}
	if id == "" {
		return usage(errOut, "the following arguments are required: id")
	}
	if remoteShow {
		return showRemote(id, out, errOut)
	}
	return showLocal(id, out, errOut)
}
func showLocal(id string, out, errOut io.Writer) int {
	db, err := store.Open(config.IndexPath())
	if err != nil {
		return fail(errOut, err)
	}
	rows, err := store.Lookup(db, id)
	db.Close()
	if err != nil {
		return fail(errOut, err)
	}
	if len(rows) == 0 {
		fmt.Fprintln(errOut, "not found: "+id)
		return 1
	}
	if len(rows) > 1 {
		fmt.Fprintf(errOut, "multiple sessions match %s; use source:id or the path locator\n", id)
		for _, r := range rows {
			fmt.Fprintf(errOut, "%s:%s\t%s\n", r.Source, r.ID, r.Path)
		}
		return 1
	}
	s, err := source.AdapterFor(rows[0].Source).Load(indexer.CandidateFor(rows[0]))
	if err != nil {
		fmt.Fprintln(errOut, "failed to load: "+rows[0].Path)
		return 1
	}
	fmt.Fprint(out, transcript.Format(s, 200000))
	return 0
}
func searchRemote(query string, filter remote.Filter, limit int, out, errOut io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hits, err := remote.Search(ctx, query, filter, limit)
	if err != nil {
		return fail(errOut, err)
	}
	if len(hits) == 0 {
		fmt.Fprintln(out, "no matches")
		return 0
	}
	for _, h := range hits {
		date := value(h.StartedAt)
		if date == "" {
			date = value(h.UpdatedAt)
		}
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", h.ID, h.Source, date, value(h.CWD))
		if h.Source != h.Provider && h.Provider != "" {
			fmt.Fprintln(out, "  provider: "+h.Provider)
		}
		if h.Title != "" {
			fmt.Fprintln(out, "  title: "+h.Title)
		}
		if h.Machine != "" {
			fmt.Fprintln(out, "  machine: "+h.Machine)
		}
		if len(h.Repos) > 0 {
			fmt.Fprintln(out, "  repos: "+strings.Join(h.Repos, ", "))
		}
		fmt.Fprintln(out, "  snippet: "+strings.Join(strings.Fields(h.Snippet), " "))
		fmt.Fprintln(out, "  path: "+h.Path)
	}
	return 0
}
func showRemote(id string, out, errOut io.Writer) int {
	return showRemoteWithLookup(id, out, errOut, remote.Show)
}

func showRemoteWithLookup(id string, out, errOut io.Writer, lookupFn func(context.Context, string, string) ([]model.Session, error)) int {
	src, lookup := remote.ParseLocator(id)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rows, err := lookupFn(ctx, src, lookup)
	if err != nil {
		return fail(errOut, err)
	}
	if len(rows) == 0 {
		fmt.Fprintln(errOut, "not found: "+id)
		return 1
	}
	if len(rows) > 1 {
		fmt.Fprintf(errOut, "multiple sessions match %s; use source:id or the path locator\n", id)
		for _, r := range rows {
			fmt.Fprintf(errOut, "%s:%s\t%s\n", r.Source, r.ID, r.Path)
		}
		return 1
	}
	fmt.Fprint(out, transcript.Format(&rows[0], 200000))
	return 0
}

type textCleaner interface {
	Text(string) (string, error)
}

// pushLocked is `sessions push`: one push per machine at a time. A push asked
// for while another runs is folded into that one (see internal/pushlock).
func pushLocked(out, errOut io.Writer) int {
	dir := config.CacheDir()
	// One push per process. A request that arrives during it stays on disk and
	// is served by the next timer run or by a trigger once the 15 minutes have
	// passed, so hooks cannot chain pushes back to back (see pushlock.TriggerInterval).
	code, ran, err := pushlock.RunAtMost(dir, 1, func() int {
		lowerPriority()
		return pushOnce(errOut)
	})
	if err != nil {
		return fail(errOut, err)
	}
	if !ran {
		fmt.Fprintln(errOut, "a push is already running; this request waits for the next run")
		return code
	}
	return code
}

// pushOnce runs one push and records how it went, success or not, in the
// shared heartbeat table.
func pushOnce(errOut io.Writer) int {
	start := time.Now()
	dir := config.CacheDir()
	if err := pushlock.MarkRun(dir, start); err != nil {
		fmt.Fprintln(errOut, "push start not recorded: "+err.Error())
	}
	// A stuck index read or upload must not hold the local push lock forever.
	// Each committed batch starts a fresh window for large refreshes.
	watchdog := time.AfterFunc(pushWatchdog, func() {
		fmt.Fprintf(errOut, "push made no progress for %s, exiting\n", pushWatchdog)
		os.Exit(3)
	})
	defer watchdog.Stop()
	res, err := runPush(errOut, func() { watchdog.Reset(pushWatchdog) })
	if err == nil && res.idle {
		// Nothing to write and the heartbeat is not due: no database connection,
		// so Neon can suspend. See remote.HeartbeatInterval.
		fmt.Fprintf(errOut, "nothing changed since the last push; no database connection (heartbeat due in %s)\n",
			res.heartbeatIn.Round(time.Minute))
		if res.skipped > 0 {
			fmt.Fprintf(errOut, "%d session(s) still skipped: could not be cleaned\n", res.skipped)
			return 1
		}
		return 0
	}
	hb := remote.Heartbeat{
		OK:        err == nil,
		Uploaded:  res.stats.Uploaded,
		Unchanged: res.stats.Unchanged,
		Deleted:   res.stats.Deleted,
		Skipped:   res.skipped,
		Duration:  time.Since(start),
		Version:   version.String(),
		OS:        runtime.GOOS + "/" + runtime.GOARCH,
	}
	if err != nil {
		hb.Error = err.Error()
		var pub publicError
		if errors.As(err, &pub) {
			hb.Error = pub.public
		}
	}
	// A push that reached for the database records its heartbeat. A push that
	// failed before that (Doppler, the index, a missing owner) reports at most
	// once per remote.FailureHeartbeatInterval, so a broken machine does not keep
	// the database awake either.
	heartbeat := res.connected || failureHeartbeatDue(dir, start)
	recorded := false
	if machine, merr := remote.Machine(); heartbeat && merr == nil && machine != "" {
		hb.Machine = machine
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if herr := remote.RecordHeartbeat(ctx, hb); herr != nil {
			fmt.Fprintln(errOut, "heartbeat not recorded: "+herr.Error())
		} else {
			recorded = true
		}
		cancel()
		if err != nil {
			// Spaces out the next failure report, and makes the next good push
			// write a heartbeat so health sees the recovery (failureReportedSince).
			_ = writeStamp(filepath.Join(dir, failureHeartbeatName), start)
		}
	}
	if err != nil {
		return fail(errOut, err)
	}
	if res.state != nil {
		if recorded {
			res.state.HeartbeatAt = time.Now().UTC()
		}
		if serr := saveCompletedPush(dir, res.state); serr != nil {
			fmt.Fprintln(errOut, "push state not saved (the next push connects anyway): "+serr.Error())
		}
	}
	fmt.Fprintf(errOut, "%d uploaded, %d unchanged (%d retagged, %d cards), %d deleted, %d failed in %.1fs\n",
		res.stats.Uploaded, res.stats.Unchanged, res.stats.Retagged, res.stats.CardsUpdated, res.stats.Deleted, res.skipped, time.Since(start).Seconds())
	if res.skipped > 0 {
		return 1
	}
	return 0
}

const (
	uploadIdleTimeout = 10 * time.Minute
	pushWatchdog      = uploadIdleTimeout + time.Minute // leave time to report a failure
)

// Each batch commits separately. Cancel a stalled connection, while allowing
// a large refresh to run for as long as it keeps committing batches.
func uploadContext(resetWatchdog func()) (context.Context, func(), func()) {
	ctx, cancel := context.WithCancel(context.Background())
	idle := time.AfterFunc(uploadIdleTimeout, cancel)
	resetWatchdog()
	return ctx, func() {
			idle.Reset(uploadIdleTimeout)
			resetWatchdog()
		}, func() {
			idle.Stop()
			cancel()
		}
}

type pushResult struct {
	stats   remote.Stats
	skipped int // sessions left out because they could not be cleaned
	// connected is true once the push reached for the database.
	connected bool
	// idle is true when nothing changed and no heartbeat was due, so the push
	// stopped before connecting. heartbeatIn is how long until one is due.
	idle        bool
	heartbeatIn time.Duration
	// state is the record to save after a successful push.
	state *remote.PushState
}

const (
	pushStateName        = "push-state.json"
	incompletePushName   = "push.incomplete"
	failureHeartbeatName = "push.failure-heartbeat"
)

func pushStatePath(dir string) string { return filepath.Join(dir, pushStateName) }

// If a process stopped between commits, the cached snapshot may be stale
// even if local edits have since been reverted. Force a fresh comparison.
func incompletePush(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, incompletePushName))
	return !os.IsNotExist(err)
}

func saveCompletedPush(dir string, state *remote.PushState) error {
	if err := remote.SaveState(pushStatePath(dir), state); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(dir, incompletePushName))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// lastFailureReport is when this machine last tried to record a failed push.
func lastFailureReport(dir string) (time.Time, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, failureHeartbeatName))
	if err != nil {
		return time.Time{}, false
	}
	last, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw)))
	if err != nil {
		return time.Time{}, false
	}
	return last, true
}

// failureHeartbeatDue spaces out heartbeats for pushes that failed before they
// reached the database. A missing or broken stamp means due.
func failureHeartbeatDue(dir string, now time.Time) bool {
	last, ok := lastFailureReport(dir)
	if !ok || last.After(now) {
		return true
	}
	return now.Sub(last) >= remote.FailureHeartbeatInterval
}

// failureReportedSince reports whether a failure was recorded after the last
// good heartbeat.
func failureReportedSince(dir string, heartbeat time.Time) bool {
	last, ok := lastFailureReport(dir)
	return ok && last.After(heartbeat)
}

func writeStamp(path string, t time.Time) error {
	return os.WriteFile(path, []byte(t.UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
}

// publicError keeps the full message for the terminal and a fixed one for the
// shared heartbeat. Doppler errors name projects and configs, and a project can
// be named like a value it stores.
type publicError struct {
	public string
	err    error
}

func (e publicError) Error() string { return e.err.Error() }
func (e publicError) Unwrap() error { return e.err }

// pushTags reads who is pushing and the folder-to-brain map. Both are checked
// before the slow refresh, so a missing owner fails in a second.
func pushTags(ctx context.Context) (string, *brainmap.Map, error) {
	owner, err := remote.Secret(ctx, "SESSIONS_OWNER")
	if err != nil || owner == "" {
		return "", nil, publicError{
			public: "SESSIONS_OWNER is not set (env or Doppler project sessions)",
			err:    errors.New("push needs SESSIONS_OWNER, your WorkOS user id: set it in the environment or in Doppler project sessions"),
		}
	}
	brains, err := brainmap.Load()
	if err != nil {
		return "", nil, publicError{public: "the brain map could not be read", err: err}
	}
	return owner, brains, nil
}

func runPush(errOut io.Writer, resetWatchdog func()) (pushResult, error) {
	var res pushResult
	tagCtx, tagCancel := context.WithTimeout(context.Background(), time.Minute)
	owner, brains, err := pushTags(tagCtx)
	tagCancel()
	if err != nil {
		return res, err
	}
	db, cleaner, err := openIndex()
	if err != nil {
		return res, publicError{public: "could not open the index or read redaction secrets from Doppler (is doppler logged in?)", err: err}
	}
	defer db.Close()
	warnSecretsOverride(errOut)
	stats, err := indexer.Refresh(db, cleaner)
	if err != nil {
		return res, err
	}
	printStats(errOut, stats)
	res.skipped = stats.Failed
	fingerprint, err := store.Meta(db, "clean_fingerprint")
	if err != nil {
		return res, err
	}
	if err := remote.CheckFingerprint(fingerprint); err != nil {
		return res, err
	}
	checker, ok := cleaner.(textCleaner)
	if !ok {
		return res, errors.New("redaction unavailable")
	}
	rows, err := store.List(db)
	if err != nil {
		return res, err
	}
	ctx, progress, stop := uploadContext(resetWatchdog)
	defer stop()
	machine, err := remote.Machine()
	if err != nil || machine == "" {
		return res, errors.New("host name unavailable")
	}
	// Reuse the digest of an identical card input. The cache holds hashes only.
	// Any row that needs writing gets its actual title and card before upload.
	dir := config.CacheDir()
	prev, _ := remote.LoadState(pushStatePath(dir))
	var cached map[string]string
	if prev != nil {
		cached = prev.DigestCache
	}
	cache, materialize, err := remote.AnnotateCached(ctx, rows, machine, brains, cached)
	if err != nil {
		return res, err
	}
	// Each row about to be uploaded must still redact to itself.
	verify := func(row store.ExportRow) bool { return rowStillClean(checker, row) }
	opts := remote.Options{
		Fingerprint: fingerprint,
		Machine:     machine,
		AllowDelete: stats.Failed == 0,
		Verify:      verify,
		VerifyCard: func(title, card string) bool {
			return stillClean(checker, title) && stillClean(checker, card)
		},
		Materialize: materialize,
		Owner:       owner,
		Brains:      brains,
		Repos:       repotag.New().ForPush,
		Progress: func(uploaded, total int) {
			progress()
			fmt.Fprintf(errOut, "committed %d of %d pending sessions\n", uploaded, total)
		},
	}
	// Decide locally whether this push would write anything. The record of the
	// last successful push says what the database holds for this machine; when
	// it matches and no heartbeat is due, do not connect at all.
	now := time.Now()
	database, dbErr := remote.DatabaseID(ctx)
	if dbErr != nil {
		database = "" // Pending treats an unknown database as a change
	}
	reason := prev.Pending(rows, opts, version.String(), database)
	if reason == "" && incompletePush(dir) {
		reason = "resume incomplete push"
	}
	if reason == "" && prev != nil && failureReportedSince(dir, prev.HeartbeatAt) {
		// health may show this machine failing; the next good push must say it
		// recovered instead of waiting for the 6 hour heartbeat.
		reason = "last push failed"
	}
	if reason == "" && !prev.HeartbeatDue(now) {
		res.idle = true
		res.heartbeatIn = remote.HeartbeatInterval - now.Sub(prev.HeartbeatAt)
		res.skipped += prev.StillFailing(rows)
		return res, nil
	}
	if reason == "" {
		reason = "heartbeat due"
	}
	if err := writeStamp(filepath.Join(dir, incompletePushName), now); err != nil {
		return res, fmt.Errorf("cannot mark push in progress: %w", err)
	}
	fmt.Fprintln(errOut, "pushing: "+reason)
	res.connected = true
	if uploadURL := os.Getenv("SESSIONS_UPLOAD_URL"); uploadURL != "" {
		token := os.Getenv("SESSIONS_UPLOAD_TOKEN")
		if token == "" {
			return res, errors.New("SESSIONS_UPLOAD_URL is set but SESSIONS_UPLOAD_TOKEN is not: create a token with create_my_token and store it in a secret store")
		}
		res.stats, err = remote.UploadHTTP(ctx, rows, uploadURL, token, machine)
	} else {
		res.stats, err = remote.Push(ctx, rows, opts)
	}
	for _, path := range res.stats.SkippedPaths {
		fmt.Fprintln(errOut, "redaction failed, skipped "+path)
	}
	res.skipped += res.stats.Failed
	if err == nil {
		res.state = remote.NewPushState(opts, version.String(), database, res.stats, time.Now())
		res.state.DigestCache = cache
		if prev != nil {
			// pushOnce moves this to now once the heartbeat is written. If that
			// fails, the old time stands and the next run tries again when due.
			res.state.HeartbeatAt = prev.HeartbeatAt
		}
	}
	return res, err
}

// pushTrigger is what agent hooks call at the end of a turn. It must return
// at once and never fail the agent: it records the request and, unless a push
// is already running (which will pick the request up), starts one detached
// from the hook, with output in the cache folder's push.log.
func pushTrigger(errOut io.Writer) int {
	dir := config.CacheDir()
	if err := pushlock.MarkPending(dir); err != nil {
		fmt.Fprintln(errOut, "push not queued: "+err.Error())
		return 0
	}
	if pushlock.Held(dir) {
		return 0
	}
	// At most one hook-started push per pushlock.TriggerInterval. The marker
	// stays, so the next timer run or a later trigger serves this request.
	if !pushlock.TriggerAllowed(dir, time.Now()) {
		return 0
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(errOut, "push not started: "+err.Error())
		return 0
	}
	logFile, err := openPushLog(dir)
	if err != nil {
		fmt.Fprintln(errOut, "push not started: "+err.Error())
		return 0
	}
	defer logFile.Close()
	fmt.Fprintf(logFile, "== %s trigger, %s\n", time.Now().Format(time.RFC3339), version.String())
	cmd := exec.Command(self, "push")
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = detached()
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(errOut, "push not started: "+err.Error())
		return 0
	}
	_ = cmd.Process.Release()
	return 0
}

// openPushLog appends to push.log and starts a new one past 1 MB.
func openPushLog(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "push.log")
	if info, err := os.Stat(path); err == nil && info.Size() > 1<<20 {
		_ = os.Rename(path, path+".1")
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

// importCmd stores each conversation of the given export zips as a file under
// the imports root. The next index or push reads them like any other source,
// so redaction still happens in one place.
func importCmd(args []string, out, errOut io.Writer) int {
	push := false
	var files []string
	for _, arg := range args {
		switch {
		case arg == "--push":
			push = true
		case strings.HasPrefix(arg, "--"):
			return usage(errOut, "unrecognized arguments: "+arg)
		default:
			files = append(files, arg)
		}
	}
	if len(files) == 0 {
		return usage(errOut, "the following arguments are required: file")
	}
	root := config.ImportsRoot()
	var total []importer.Summary
	failed := false
	for _, file := range files {
		summary, err := importer.ImportZip(file, root, importer.DefaultLimits)
		total = importer.Merge(total, summary)
		if err != nil {
			fmt.Fprintf(errOut, "%s: %v\n", file, err)
			failed = true
		}
	}
	for _, s := range total {
		fmt.Fprintf(out, "%s: %d imported, %d unchanged, %d skipped\n", s.Source, s.Imported, s.Unchanged, s.Skipped)
	}
	if failed {
		return 1
	}
	if push {
		return pushLocked(out, errOut)
	}
	fmt.Fprintln(out, "stored in "+root+"; the next push uploads them")
	return 0
}

func healthCmd(args []string, out, errOut io.Writer) int {
	expected := splitList(os.Getenv("SESSIONS_EXPECTED_MACHINES"))
	maxAge := health.DefaultMaxAge
	channel := ""
	statePath := filepath.Join(config.CacheDir(), "health-alert.json")
	for i := 0; i < len(args); i++ {
		flag := args[i]
		switch flag {
		case "--expect", "--max-age", "--notify-slack", "--state":
			i++
			if i >= len(args) {
				return usage(errOut, "argument "+flag+": expected one argument")
			}
		default:
			return usage(errOut, "unrecognized arguments: "+flag)
		}
		switch flag {
		case "--expect":
			expected = splitList(args[i])
		case "--max-age":
			d, err := time.ParseDuration(args[i])
			if err != nil || d <= 0 {
				return usage(errOut, "argument --max-age: invalid duration: '"+args[i]+"'")
			}
			maxAge = d
		case "--notify-slack":
			channel = args[i]
		case "--state":
			statePath = args[i]
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	now := time.Now()
	rows, readErr := remote.Heartbeats(ctx)
	if readErr != nil && channel == "" {
		return fail(errOut, readErr)
	}
	var machines []health.Machine
	if readErr == nil {
		machines = health.Build(rows, expected, now, maxAge)
		if err := health.Write(out, machines, now); err != nil {
			return fail(errOut, err)
		}
	}
	if channel == "" {
		for _, m := range machines {
			if m.Bad() {
				return 1
			}
		}
		return 0
	}
	prev, err := health.LoadState(statePath)
	if err != nil {
		return fail(errOut, err)
	}
	var changes []health.Change
	var next map[string]string
	if readErr != nil {
		fmt.Fprintln(errOut, readErr)
		changes, next = health.Unreachable(prev, readErr.Error())
	} else {
		changes, next = health.Transitions(prev, machines)
	}
	if len(changes) > 0 {
		project := envOr("SESSIONS_SLACK_DOPPLER_PROJECT", "claudito")
		cfg := envOr("SESSIONS_SLACK_DOPPLER_CONFIG", "prd")
		token, err := remote.DopplerSecret(ctx, "SLACK_BOT_TOKEN", project, cfg)
		if err != nil {
			return fail(errOut, err)
		}
		// State is saved only after Slack accepts the message, so a failed post
		// is retried on the next run instead of being lost.
		if err := health.PostSlack(ctx, token, channel, health.Message(changes, now), health.Blocks(changes, now)...); err != nil {
			return fail(errOut, err)
		}
		fmt.Fprintf(errOut, "posted %d change(s) to Slack\n", len(changes))
	}
	if err := health.SaveState(statePath, next); err != nil {
		return fail(errOut, err)
	}
	if readErr != nil {
		return 1
	}
	return 0
}

// backfillCmd gives every row in the shared database a clean title and a card.
func backfillCmd(args []string, out, errOut io.Writer) int {
	dry := false
	for _, a := range args {
		if a != "--dry-run" {
			return usage(errOut, "unrecognized arguments: "+a)
		}
		dry = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	cleaner, err := clean.Load(ctx)
	if err != nil {
		return fail(errOut, errors.New("could not read redaction secrets from Doppler (is doppler logged in?)"))
	}
	checker, ok := any(cleaner).(textCleaner)
	if !ok {
		return fail(errOut, errors.New("redaction unavailable"))
	}
	stats, err := remote.BackfillCards(ctx, func(text string) bool { return stillClean(checker, text) }, dry)
	if err != nil {
		return fail(errOut, err)
	}
	verb := "updated"
	if dry {
		verb = "would update"
	}
	fmt.Fprintf(out, "%d rows read, %s %d, %d skipped, in %.1fs\n", stats.Rows, verb, stats.Updated, stats.Skipped, stats.Elapsed.Seconds())
	return 0
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}
func rowStillClean(checker textCleaner, row store.ExportRow) bool {
	if !stillClean(checker, row.Title) || !stillClean(checker, row.Body) || !stillClean(checker, row.Card) {
		return false
	}
	for _, turn := range row.Turns {
		if !stillClean(checker, turn.Text) {
			return false
		}
	}
	return true
}
func stillClean(checker textCleaner, text string) bool {
	got, err := checker.Text(text)
	return err == nil && got == text
}
func statsCode(s indexer.Stats) int {
	for _, warning := range s.Warnings {
		if strings.HasPrefix(warning, "redaction failed") {
			return 1
		}
	}
	return 0
}
func warnSecretsOverride(w io.Writer) {
	if os.Getenv("SESSIONS_SECRETS_JSON") != "" {
		fmt.Fprintln(w, "warning: SESSIONS_SECRETS_JSON is set; Doppler was not read")
	}
}
func printStats(w io.Writer, s indexer.Stats) {
	fmt.Fprintf(w, "%d upserted, %d unchanged, %d deleted, %d failed\n", s.Upserted, s.Unchanged, s.Deleted, s.Failed)
	for _, warning := range s.Warnings {
		fmt.Fprintln(w, warning)
	}
}
func fail(w io.Writer, err error) int { fmt.Fprintln(w, err); return 1 }
func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
