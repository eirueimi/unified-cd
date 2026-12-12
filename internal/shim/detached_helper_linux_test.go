//go:build linux

package shim

import "os"

// helperMain lets the test binary double as the ucd-sh supervisor (re-exec'd
// by ExecDetached through os.Executable) and as a short-lived ExecDetached
// caller. It reports whether it handled the invocation.
func helperMain() bool {
	if len(os.Args) > 1 && os.Args[1] == "__supervise" {
		os.Exit(SuperviseArgs(os.Args[2:]))
		return true
	}
	if os.Getenv("UCD_DETACHED_HELPER") == "caller" {
		if err := ExecDetached(os.Getenv("UCD_DETACHED_DIR"), false, []string{"sh", "-c", "sleep 1; echo done"}); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		os.Exit(0)
		return true
	}
	return false
}
