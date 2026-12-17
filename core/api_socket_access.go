package core

import (
	"fmt"
	"os"
)

// apiSocketMode is the permission the API socket is given under opts.
func apiSocketMode(opts APISocketOptions) (os.FileMode, error) {
	mode := opts.Mode
	if mode == 0 {
		mode = 0o600
	}
	if mode&^os.FileMode(0o660) != 0 || mode&0o600 != 0o600 {
		return 0, fmt.Errorf("api socket mode %#o: only 0600 or 0660 are allowed", mode)
	}
	if mode&0o060 != 0 && opts.Group == "" {
		return 0, fmt.Errorf("api socket mode %#o needs a socket group", mode)
	}
	return mode, nil
}
