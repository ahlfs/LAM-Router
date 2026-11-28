//go:build !unix

package executor

// sweepOrphanTestBrowsers does nothing on this platform: the sweep reads the
// process table from /proc, which only Unix systems have. Tests here rely on
// KillDetached in TestMain, which already runs against the shared test profile
// before that directory is removed.
func sweepOrphanTestBrowsers() {}
