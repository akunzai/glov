// Package display sets the guest's screen resolution for the host's viewer
// (display.set, Windows only; see docs/guest-protocol.md).
package display

import "github.com/akunzai/glov/guest/proto"

// Limits on a requested size, in pixels.
const (
	MinSize = 320
	MaxSize = 8192
)

// SetParams is the display.set params: the size the host would like to show.
type SetParams struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Mode is one resolution the display driver offers.
type Mode struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Validate refuses a size outside MinSize..MaxSize.
func (p SetParams) Validate() error {
	if p.Width < MinSize || p.Height < MinSize || p.Width > MaxSize || p.Height > MaxSize {
		return proto.Errorf(proto.CodeInvalidParams, "width and height must be %d-%d, got %dx%d", MinSize, MaxSize, p.Width, p.Height)
	}
	return nil
}

// Pick chooses the mode for a w x h view: that size when the driver offers
// it, else the largest offered mode that fits inside it, else the smallest
// offered mode. ok is false only when there are no modes.
func Pick(modes []Mode, w, h int) (m Mode, ok bool) {
	var fit, smallest *Mode
	for i := range modes {
		c := &modes[i]
		if c.Width == w && c.Height == h {
			return *c, true
		}
		if c.Width <= w && c.Height <= h && (fit == nil || area(*c) > area(*fit)) {
			fit = c
		}
		if smallest == nil || area(*c) < area(*smallest) {
			smallest = c
		}
	}
	switch {
	case fit != nil:
		return *fit, true
	case smallest != nil:
		return *smallest, true
	}
	return Mode{}, false
}

func area(m Mode) int { return m.Width * m.Height }
