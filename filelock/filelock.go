package filelock

import "errors"

var ErrHeld = errors.New("lock held")
