package store

import "testing"

// OnlineBuildsForTest are the indexes the runner builds before a file: name and
// definition.
func OnlineBuildsForTest(version int) [][2]string { return namesAndDefs(onlineBuilds[version]) }

// LeftOutIndexesForTest are the indexes BuildLeftOutIndexes builds.
func LeftOutIndexesForTest() [][2]string { return namesAndDefs(leftOutIndexes) }

func namesAndDefs(xs []onlineIndex) [][2]string {
	out := make([][2]string, len(xs))
	for i, x := range xs {
		out[i] = [2]string{x.name, x.def}
	}
	return out
}

// SetBeforeOnlineFileForTest runs f between the online builds and their file.
func SetBeforeOnlineFileForTest(t *testing.T, f func(version int)) {
	beforeOnlineFile = f
	t.Cleanup(func() { beforeOnlineFile = nil })
}
