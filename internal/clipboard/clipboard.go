package clipboard

import (
	"context"
	"errors"
)

type Format int

const (
	FormatText Format = iota
	FormatImage
)

var (
	ErrUnsupported = errors.New("clipboard operations are not supported on this platform")
	ErrEmpty       = errors.New("clipboard is empty or holds an unsupported format")
)

func Init() error {
	return initClipboard()
}

func WriteText(text string) {
	writeText(text)
}

func Read(f Format) ([]byte, error) {
	return read(f)
}

type WatchData struct {
	Format Format
	Bytes  []byte
}

func Watch(ctx context.Context) <-chan WatchData {
	return watch(ctx)
}
