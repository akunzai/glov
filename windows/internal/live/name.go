package live

import (
	"fmt"
	"strings"

	"github.com/akunzai/glov/windows/internal/winname"
)

// checkName refuses, with ErrName, a path from the guest that a Windows
// folder cannot hold as itself (winname.Valid), before the host's file
// system sees it. It mirrors the Guest Service's own check
// (guest/internal/mirror/paths.go checkRel) and adds Windows' rules. It
// refuses rather than changes a name; os.Root keeps whatever gets through
// inside the root regardless.
func checkName(p string) error {
	for seg := range strings.SplitSeq(p, "/") {
		if !winname.Valid(seg) {
			return fmt.Errorf("%q: %w", p, ErrName)
		}
	}
	return nil
}
