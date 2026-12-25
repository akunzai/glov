package viewer

import (
	"strings"
	"unicode"

	"github.com/akunzai/glov/windows/internal/api"
)

// Virtual-key codes the viewer treats by themselves.
// https://learn.microsoft.com/en-us/windows/win32/inputdev/virtual-key-codes
const (
	vkEnter = 0x0d
	vkAlt   = 0x12
	vkSpace = 0x20
	// vkIME is a key an input method took, and vkPacket a character without
	// a key (an on-screen keyboard).
	vkIME    = 0xe5
	vkPacket = 0xe7
)

// special are the keys that print nothing, by virtual-key code, as glovd
// names them.
var special = map[uint16]string{
	vkEnter: "enter", 0x09: "tab", vkSpace: "space", 0x08: "backspace", 0x2e: "delete", 0x1b: "esc",
	0x2d: "insert", 0x24: "home", 0x23: "end", 0x21: "pageup", 0x22: "pagedown",
	0x25: "left", 0x26: "up", 0x27: "right", 0x28: "down", 0x5d: "menu",
	0x70: "f1", 0x71: "f2", 0x72: "f3", 0x73: "f4", 0x74: "f5", 0x75: "f6",
	0x76: "f7", 0x77: "f8", 0x78: "f9", 0x79: "f10", 0x7a: "f11", 0x7b: "f12",
}

// Key is a key press as Windows reports it.
type Key struct {
	VK uint16
	// Base is what the key types by itself in the PC's keyboard layout, or 0.
	Base rune
	// Ctrl, Alt, Shift and Win are the modifiers that are down.
	Ctrl, Alt, Shift, Win bool
	// AltGr: Ctrl and Alt are the layout's AltGr key, which makes characters.
	AltGr bool
	// Repeat: the key was down already.
	Repeat bool
}

// Action is what the window does with a key.
type Action int

const (
	// Drop: nothing.
	Drop Action = iota
	// Send sends the Op to the guest.
	Send
	// Translate has Windows make characters of it, for Text.
	Translate
	// Local leaves it to Windows, which opens the menu or closes the window.
	Local
	// FullScreen enters or leaves full screen.
	FullScreen
)

// Keyboard decides what becomes of keys. The zero value has none down.
type Keyboard struct {
	// alt: Alt is down and nothing was pressed with it so far. swallowAlt: its
	// release belongs to a shortcut of the viewer's.
	alt, swallowAlt bool
}

// Down decides about a key press. forwarding says that input goes to the
// guest; if not, every key but the viewer's own shortcut is the PC's.
func (k *Keyboard) Down(key Key, forwarding bool) (Action, Op) {
	if key.VK == vkAlt {
		k.alt = !key.AltGr && !key.Ctrl && !key.Shift && !key.Win && (k.alt || !key.Repeat)
	} else {
		k.alt = false
	}
	if key.VK == vkEnter && key.Ctrl && key.Alt {
		k.swallowAlt = true
		if key.Repeat {
			return Drop, Op{}
		}
		return FullScreen, Op{}
	}
	if !forwarding {
		return Local, Op{}
	}
	if key.Win || key.VK == vkIME || key.VK == vkAlt {
		return Drop, Op{}
	}
	chord := key.Ctrl || key.Alt
	var parts []string
	for _, m := range []struct {
		down bool
		name string
	}{{key.Ctrl, "ctrl"}, {key.Alt, "alt"}, {key.Shift, "shift"}} {
		if m.down {
			parts = append(parts, m.name)
		}
	}
	name, isSpecial := special[key.VK]
	switch {
	case isSpecial && (key.VK != vkSpace || chord):
	case !chord || key.AltGr || key.VK == vkPacket:
		return Translate, Op{}
	case key.Base == '+': // which joins a chord: the key it is on in the guest
		if name = "="; !key.Shift {
			parts = append(parts, "shift")
		}
	case !printable(key.Base):
		return Drop, Op{} // also Ctrl, Shift and Caps Lock themselves
	default:
		name = string(unicode.ToLower(key.Base))
	}
	return Send, Op{Method: api.MethodKey, Text: strings.Join(append(parts, name), "+")}
}

// Up decides about a key's release. Alt pressed and released by itself is
// sent as a key, which opens a menu in the guest.
func (k *Keyboard) Up(vk uint16, forwarding bool) (Action, Op) {
	if vk == vkAlt {
		alone, swallow := k.alt, k.swallowAlt
		k.alt, k.swallowAlt = false, false
		switch {
		case swallow:
			return Drop, Op{}
		case alone && forwarding:
			return Send, Op{Method: api.MethodKey, Text: "alt"}
		}
	}
	k.alt = false // for a key only whose release is seen, as Print Screen's
	if forwarding {
		return Drop, Op{}
	}
	return Local, Op{}
}

// Interrupt tells it that a pointer button or the wheel was used, or the window lost the
// keyboard: Alt is not pressed by itself then.
func (k *Keyboard) Interrupt() { k.alt = false }

// Text is what to send for a character Windows made of a key: only printable
// US-ASCII can be typed in the guest.
func Text(r rune) (op Op, ok bool) {
	return Op{Method: api.MethodType, Text: string(r)}, printable(r)
}

func printable(r rune) bool { return r >= 0x20 && r < 0x7f }
