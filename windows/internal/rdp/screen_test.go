package rdp

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestResizesAreCheap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s screen
		if err := s.resize(400, 300); err != nil {
			t.Fatal(err)
		}
		s.img.Pix[0], s.seen[0] = 9, true
		pix, seen := &s.img.Pix[0], &s.seen[0]
		for i := range maxResizes - 1 {
			w := 400 - 100*(i%2)
			if err := s.resize(w, 300); err != nil {
				t.Fatal(err)
			}
			if &s.img.Pix[0] != pix || &s.seen[0] != seen {
				t.Fatal("a screen that fits was allocated anew")
			}
			if s.img.Pix[0] != 0 || s.img.Pix[3] != 0xff || s.seen[0] || s.unseen != w*300 || len(s.img.Pix) != w*300*4 || s.img.Stride != w*4 {
				t.Fatal("the screen is not empty")
			}
		}
		if err := s.resize(400, 300); !errors.Is(err, errMalformed) {
			t.Errorf("one more: %v", err)
		}
		time.Sleep(61 * time.Second)
		if err := s.resize(400, 300); err != nil {
			t.Errorf("a minute later: %v", err)
		}
	})
}
