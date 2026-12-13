package appenv

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Clock returns the variables that make an app start at the given time. The clock
// keeps running from there.
func Clock(at time.Time) ([]string, error) {
	if runtime.GOOS != "linux" {
		return nil, errors.New("--freeze-clock only works on Linux")
	}
	for _, pattern := range []string{"/usr/lib/*/faketime/libfaketimeMT.so.1", "/usr/lib*/faketime/libfaketimeMT.so.1", "/usr/local/lib/faketime/libfaketimeMT.so.1"} {
		found, err := filepath.Glob(pattern)
		if err != nil || len(found) == 0 {
			continue
		}
		preload := found[0]
		if before := os.Getenv("LD_PRELOAD"); before != "" {
			preload = before + ":" + preload
		}
		return []string{
			"LD_PRELOAD=" + preload,
			"FAKETIME=@" + at.Local().Format(time.DateTime),
			"FAKETIME_DONT_FAKE_MONOTONIC=1", // timeouts depend on it
		}, nil
	}
	return nil, errors.New("--freeze-clock needs libfaketime, e.g. from the package faketime")
}
