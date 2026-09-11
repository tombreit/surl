package web

// sourceRepo is where surl's code lives. It belongs to the software, not to an
// installation, so unlike the brand it is not configurable.
const sourceRepo = "https://github.com/tombreit/surl"

// buildInfo is what the footer says about the running binary.
type buildInfo struct {
	Rev string // short commit hash, or "dev" when the commit is unknown
	URL string // the commit in sourceRepo; empty when there is nothing to link
}

func newBuildInfo(commit string) buildInfo {
	if !isCommitHash(commit) {
		return buildInfo{Rev: "dev"}
	}
	return buildInfo{Rev: commit[:7], URL: sourceRepo + "/commit/" + commit}
}

// isCommitHash reports whether s looks like a git object name. The value comes
// from a linker flag, so it is checked before it ends up in an href.
func isCommitHash(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}
