//go:build (darwin || linux || windows || freebsd || openbsd || netbsd) && !ios && !android

package clipboard

import (
	"context"

	"golang.design/x/clipboard"
)

func initClipboard() error {
	return clipboard.Init()
}

func writeText(text string) {
	clipboard.Write(clipboard.FmtText, []byte(text))
}

func read(f Format) ([]byte, error) {
	var format clipboard.Format
	switch f {
	case FormatText:
		format = clipboard.FmtText
	case FormatImage:
		format = clipboard.FmtImage
	default:
		return nil, ErrEmpty
	}
	data := clipboard.Read(format)
	if data == nil {
		return nil, ErrEmpty
	}
	return data, nil
}

func watch(ctx context.Context) <-chan WatchData {
	src := clipboard.Watch(ctx, clipboard.FmtImage)
	out := make(chan WatchData, 1)
	go func() {
		defer close(out)
		for data := range src {
			select {
			case out <- WatchData{Format: FormatImage, Bytes: data.Bytes}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}
