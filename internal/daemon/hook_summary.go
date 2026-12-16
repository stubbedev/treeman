package daemon

type hookSummaryKey struct{}

const (
	finalizeCompleteMessage       = "daemon-detached setup + prepare complete"
	watchRePrepareCompleteMessage = "watch re-prepare complete"
)
