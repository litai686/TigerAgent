//go:build !darwin

package notification

import (
	_ "embed"
)

//go:embed admAgent-icon-solo.png
var Icon []byte
