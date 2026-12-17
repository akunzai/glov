package display

import (
	"errors"
	"testing"

	"github.com/akunzai/glov/guest/proto"
)

func TestPick(t *testing.T) {
	modes := []Mode{{800, 600}, {1280, 800}, {1920, 1080}, {1512, 982}, {1680, 1050}, {3840, 2160}}
	for _, tc := range []struct {
		name string
		w, h int
		want Mode
	}{
		{"exact custom mode", 1512, 982, Mode{1512, 982}},
		{"largest that fits", 1700, 1100, Mode{1680, 1050}},
		{"height rules out the wider modes", 1920, 1000, Mode{1512, 982}},
		{"smaller than every mode", 640, 480, Mode{800, 600}},
		{"larger than every mode", 9000, 9000, Mode{3840, 2160}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := Pick(modes, tc.w, tc.h); !ok || got != tc.want {
				t.Fatalf("Pick(%dx%d) = %v, %v; want %v", tc.w, tc.h, got, ok, tc.want)
			}
		})
	}
	if _, ok := Pick(nil, 1280, 800); ok {
		t.Fatal("Pick with no modes reported a mode")
	}
}

func TestValidate(t *testing.T) {
	for _, p := range []SetParams{{0, 600}, {800, 0}, {MinSize - 1, 600}, {800, MaxSize + 1}} {
		var e *proto.Error
		if err := p.Validate(); err == nil || !errors.As(err, &e) || e.Code != proto.CodeInvalidParams {
			t.Errorf("Validate(%v) = %v, want invalid params", p, err)
		}
	}
	if err := (SetParams{1512, 982}).Validate(); err != nil {
		t.Errorf("Validate(1512x982) = %v", err)
	}
}
