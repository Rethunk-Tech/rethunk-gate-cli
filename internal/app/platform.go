package app

import "path/filepath"

// absPath makes a base absolute: children run in the project directory, so a
// relative one handed to them would name a different place.
func absPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}
