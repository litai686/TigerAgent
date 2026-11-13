//go:build !((darwin || linux || windows || freebsd || openbsd || netbsd) && !ios && !android)

package clipboard

import "context"

func initClipboard() error {
	return ErrUnsupported
}

func writeText(string) {}

func read(Format) ([]byte, error) {
	return nil, ErrUnsupported
}

func watch(context.Context) <-chan WatchData {
	ch := make(chan WatchData)
	close(ch)
	return ch
}
