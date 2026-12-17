//go:build !windows

package display

import "errors"

// HelperCommand is served only on Windows.
const HelperCommand = "display-set"

// Set is nil: display.set is served only on Windows.
var Set func(SetParams) (Mode, error)

// RunHelper is refused: only Windows guests set their resolution this way.
func RunHelper([]string) error { return errors.New(HelperCommand + " is only available on Windows") }
