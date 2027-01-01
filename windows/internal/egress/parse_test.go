package egress

import "testing"

// A line end the parser does not see could be one to the upstream, and what
// follows it a request to a host nobody checked.
func TestParseRefusesABareLineEnd(t *testing.T) {
	good := "GET http://a.example/x HTTP/1.1\r\nHost: a.example\r\nX: 1\r\n\r\n"
	if _, ok := parse([]byte(good)); !ok {
		t.Fatal("refused a plain request")
	}
	for _, sep := range []string{"\n", "\r", "\x00", "\n\n"} {
		head := "GET http://a.example/x HTTP/1.1\r\nHost: a.example\r\nX: 1" + sep + "GET /y HTTP/1.1\r\n\r\n"
		if _, ok := parse([]byte(head)); ok {
			t.Errorf("%q let through", sep)
		}
	}
}
