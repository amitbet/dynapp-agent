//go:build !darwin && !linux && !windows

package hosted

import (
	"errors"
	"io"
)

const watchSupported = false

func startNativeWatcher([]string, watchSink, *serverLog) (io.Closer, error) {
	return nil, errors.New("no native file watcher on this platform")
}
