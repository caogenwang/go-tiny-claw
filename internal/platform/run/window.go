package run

// A live window is not the paginated task list. Keep the claimed run first,
// then the oldest queued work, plus a separate set ordered by finish time.
const (
	LiveLimit     = 16
	FinishedLimit = 8
)

// WindowRow identifies every selected member, even an unchanged one. Snapshot
// is omitted only if the reader's previous window already held this version.
type WindowRow struct {
	ID       string
	Version  int64
	Snapshot *Snapshot
}
