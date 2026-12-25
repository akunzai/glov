package viewer

import (
	"testing"

	"github.com/akunzai/glov/windows/internal/api"
)

func TestKeys(t *testing.T) {
	const f4, f10, del, left, capsLock, ctrl = 0x73, 0x79, 0x2e, 0x25, 0x14, 0x11
	send := func(chord string) (Action, Op) { return Send, Op{Method: api.MethodKey, Text: chord} }
	nothing := func(a Action) func() (Action, Op) { return func() (Action, Op) { return a, Op{} } }
	chord := func(s string) func() (Action, Op) { return func() (Action, Op) { return send(s) } }
	for _, c := range []struct {
		name string
		key  Key
		want func() (Action, Op)
	}{
		{"a letter", Key{VK: 'A', Base: 'A'}, nothing(Translate)},
		{"a shifted letter", Key{VK: 'A', Base: 'A', Shift: true}, nothing(Translate)},
		{"space", Key{VK: vkSpace, Base: ' '}, nothing(Translate)},
		{"a character without a key", Key{VK: vkPacket}, nothing(Translate)},
		{"enter", Key{VK: vkEnter, Base: '\r'}, chord("enter")},
		{"shift+left", Key{VK: left, Shift: true}, chord("shift+left")},
		{"ctrl+c", Key{VK: 'C', Base: 'C', Ctrl: true}, chord("ctrl+c")},
		{"ctrl+shift+s", Key{VK: 'S', Base: 'S', Ctrl: true, Shift: true}, chord("ctrl+shift+s")},
		{"ctrl+alt+x", Key{VK: 'X', Base: 'X', Ctrl: true, Alt: true}, chord("ctrl+alt+x")},
		{"alt+f", Key{VK: 'F', Base: 'F', Alt: true}, chord("alt+f")},
		{"alt+space", Key{VK: vkSpace, Base: ' ', Alt: true}, chord("alt+space")},
		{"alt+f4", Key{VK: f4, Alt: true}, chord("alt+f4")},
		{"f10", Key{VK: f10}, chord("f10")},
		{"ctrl and the + key of another layout", Key{VK: 0xbb, Base: '+', Ctrl: true}, chord("ctrl+shift+=")},
		{"AltGr+Q, an @ in Germany", Key{VK: 'Q', Base: 'Q', Ctrl: true, Alt: true, AltGr: true}, nothing(Translate)},
		{"AltGr+Delete", Key{VK: del, Ctrl: true, Alt: true, AltGr: true}, chord("ctrl+alt+delete")},
		{"ctrl and a key no US keyboard has", Key{VK: 0xba, Base: 'Ü', Ctrl: true}, nothing(Drop)},
		{"Caps Lock", Key{VK: capsLock}, nothing(Translate)}, // which makes nothing of it
		{"Ctrl by itself", Key{VK: ctrl, Ctrl: true}, nothing(Drop)},
		{"a Windows shortcut", Key{VK: 'E', Base: 'E', Win: true}, nothing(Drop)},
		{"a key an input method took", Key{VK: vkIME}, nothing(Drop)},
		{"full screen", Key{VK: vkEnter, Ctrl: true, Alt: true}, nothing(FullScreen)},
		{"full screen, held", Key{VK: vkEnter, Ctrl: true, Alt: true, Repeat: true}, nothing(Drop)},
	} {
		var k Keyboard
		action, op := k.Down(c.key, true)
		if wantAction, wantOp := c.want(); action != wantAction || op != wantOp {
			t.Errorf("%s: %v %+v, want %v %+v", c.name, action, op, wantAction, wantOp)
		}
		action, op = k.Down(c.key, false)
		if want := Local; action != want && c.key.VK != vkEnter || op != (Op{}) {
			t.Errorf("%s, not forwarding: %v %+v", c.name, action, op)
		}
	}
	var k Keyboard
	if action, _ := k.Down(Key{VK: vkEnter, Ctrl: true, Alt: true}, false); action != FullScreen {
		t.Error("full screen cannot be left in read-only mode")
	}
}

func TestAltByItself(t *testing.T) {
	alt := Key{VK: vkAlt, Alt: true}
	for _, c := range []struct {
		name       string
		then       func(*Keyboard)
		forwarding bool
		want       Action
	}{
		{"alone", func(*Keyboard) {}, true, Send},
		{"held", func(k *Keyboard) { held := alt; held.Repeat = true; k.Down(held, true) }, true, Send},
		{"with a key", func(k *Keyboard) { k.Down(Key{VK: 'F', Base: 'F', Alt: true}, true) }, true, Drop},
		{"with a key whose press is not seen", func(k *Keyboard) { k.Up(0x2c, true) }, true, Drop},
		{"with a click", func(k *Keyboard) { k.Interrupt() }, true, Drop},
		{"not forwarding", func(*Keyboard) {}, false, Local},
		{"after full screen, not forwarding", func(k *Keyboard) { k.Down(Key{VK: vkEnter, Ctrl: true, Alt: true}, false) }, false, Drop},
	} {
		var k Keyboard
		k.Down(alt, c.forwarding)
		c.then(&k)
		if action, op := k.Up(vkAlt, c.forwarding); action != c.want || (action == Send && op.Text != "alt") {
			t.Errorf("%s: %v %+v, want %v", c.name, action, op, c.want)
		}
		if action, _ := k.Up(vkAlt, true); action != Drop {
			t.Errorf("%s: released twice", c.name)
		}
	}
	for _, key := range []Key{{VK: vkAlt, Alt: true, Ctrl: true, AltGr: true}, {VK: vkAlt, Alt: true, Ctrl: true}, {VK: vkAlt, Alt: true, Repeat: true}} {
		var k Keyboard
		k.Down(key, true)
		if action, _ := k.Up(vkAlt, true); action != Drop {
			t.Errorf("%+v is taken for Alt by itself", key)
		}
	}
}

func TestText(t *testing.T) {
	for r, want := range map[rune]bool{'a': true, '~': true, ' ': true, '@': true, 'é': false, '中': false, '\t': false, 0x7f: false, 0xd83d: false} {
		if op, ok := Text(r); ok != want || ok && op.Text != string(r) {
			t.Errorf("Text(%q) = %+v %v", r, op, ok)
		}
	}
}
