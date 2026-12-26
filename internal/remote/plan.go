package remote

import "errors"

// Row is one cleaned session ready to upload, or the state of one remote row.
// Owner and Brain are read from the remote side only; "" stands for NULL.
type Row struct {
	Source, ID, Revision, Fingerprint string
	Owner, Brain                      string
	// Digest is the hash of the title and card the row carries ("" for NULL on
	// the remote side, and for a local row that was not annotated).
	Digest string
	// Repos are the GitHub repos tagged on the remote row. ReposKnown is false
	// when the column is NULL (never tagged), true for an empty array.
	Repos           []string
	ReposKnown      bool
	Owned           bool
	HasTurns        bool
	FailedInputHash string `json:"failed_input_hash,omitempty"`
}

// CheckFingerprint refuses an index that was not cleaned with Doppler.
func CheckFingerprint(fingerprint string) error {
	switch {
	case fingerprint == "":
		return errors.New("refusing to push: index has no clean fingerprint")
	case len(fingerprint) >= len("v1-override:") && fingerprint[:len("v1-override:")] == "v1-override:":
		return errors.New("refusing to push: SESSIONS_SECRETS_JSON is set")
	default:
		return nil
	}
}

type plan struct {
	upsert []Row
	remove []Row
}

// A complete local copy repairs missing turns. An empty copy must never
// erase a fuller transcript already stored at the same revision and policy.
func storedMatches(local, stored Row) bool {
	return local.Revision == stored.Revision && local.Fingerprint == stored.Fingerprint &&
		(!local.HasTurns || stored.HasTurns)
}

func planSync(local, remote []Row, allowDelete bool) plan {
	have := map[string]Row{}
	for _, row := range remote {
		have[key(row)] = row
	}
	var out plan
	seen := map[string]bool{}
	for _, row := range local {
		seen[key(row)] = true
		prev, ok := have[key(row)]
		if !ok || !storedMatches(row, prev) {
			out.upsert = append(out.upsert, row)
		}
	}
	if allowDelete {
		for _, row := range remote {
			if !seen[key(row)] {
				out.remove = append(out.remove, row)
			}
		}
	}
	return out
}

func key(row Row) string { return row.Source + "\x00" + row.ID }
