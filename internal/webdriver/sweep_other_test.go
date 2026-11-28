//go:build !unix

package webdriver

// sweepOrphanTestBrowsers does nothing on this platform.
//
// The sweep reads the process table from /proc, which only Unix systems have.
// Tests on this platform rely on KillDetached at cleanup instead; a browser
// that survives keeps its profile lock only, and the profile lives under the
// system temp directory that the test framework removes.
func sweepOrphanTestBrowsers() {}
