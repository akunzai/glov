package unattend

import "testing"

func TestTimeZone(t *testing.T) {
	if got, err := TimeZone("taipei standard time"); err != nil || got != "Taipei Standard Time" {
		t.Errorf("TimeZone = %q, %v", got, err)
	}
	if got, err := TimeZone(""); err != nil || got == "" {
		t.Errorf("the host's = %q, %v", got, err)
	}
	if got, err := TimeZone("Asia/Taipei"); err == nil {
		t.Errorf("an IANA name gave %q", got)
	}
}
