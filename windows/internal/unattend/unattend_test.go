package unattend

import (
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"
)

func answer(t *testing.T, a Answers) string {
	t.Helper()
	b, err := a.AnswerFile()
	if err != nil {
		t.Fatal(err)
	}
	for d := xml.NewDecoder(strings.NewReader(string(b))); ; {
		if _, err := d.Token(); errors.Is(err, io.EOF) {
			return string(b)
		} else if err != nil {
			t.Fatalf("the answer file is no XML: %v\n%s", err, b)
		}
	}
}

func TestAnswerFileSetsWhatTheVMWasCreatedWith(t *testing.T) {
	s := answer(t, Answers{Language: "zh-TW", Edition: "Core", TimeZone: "Taipei Standard Time", Password: `a<&"b`})
	for _, want := range []string{
		"<UILanguage>zh-TW</UILanguage>", "<InputLocale>0409:00000409;0404:00000404</InputLocale>", "<TimeZone>Taipei Standard Time</TimeZone>",
		"<Value>Windows 11 Home</Value>", "YTMG3-N6DKC-DKB77-7M9GH-8HVX7", "<Password><Value>a&lt;&amp;&#34;b</Value>", "LabConfig /v BypassTPMCheck",
		"FileSystemLabel " + Label, ScriptFile,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("the answer file lacks %s", want)
		}
	}
	for _, not := range []string{"arm64", "NetKVM", "BypassSecureBootCheck", "{{", "<no value>"} {
		if strings.Contains(s, not) {
			t.Errorf("the answer file has %s", not)
		}
	}
	if s := answer(t, Answers{Language: "en-US", Edition: "Professional", TimeZone: "UTC", Password: "p"}); !strings.Contains(s, "<InputLocale>0409:00000409</InputLocale>") || !strings.Contains(s, "Windows 11 Pro<") {
		t.Errorf("en-US Professional: %s", s)
	}
}

func TestEditionAndLanguageTakeAnyCase(t *testing.T) {
	for in, want := range map[string]string{"professional": "Professional", "CORE": "Core", "Core": "Core"} {
		if got, err := Edition(in); err != nil || got != want {
			t.Errorf("Edition(%s) = %q, %v", in, got, err)
		}
	}
	if _, err := Edition("Enterprise"); err == nil || !strings.Contains(err.Error(), "Core or Professional") {
		t.Errorf("Edition(Enterprise) = %v, want the editions there are", err)
	}
	for in, want := range map[string]string{"zh-tw": "zh-TW", "EN-us": "en-US", "sr-latn-rs": "sr-latn-rs", "en": "en"} {
		if got := LanguageTag(in); got != want {
			t.Errorf("LanguageTag(%s) = %q, want %q", in, got, want)
		}
	}
}

func TestTheSetupScriptIsASCIIAndLeavesNoPassword(t *testing.T) {
	s := string(Script)
	for i, r := range s {
		if r > 0x7e {
			t.Fatalf("setup.ps1 has %q at byte %d: Windows PowerShell reads it in the ANSI code page", r, i)
		}
	}
	for _, want := range []string{DoneMarker, FailedMarker, LogFile, GuestFile, PowerShellInstaller, `Panther\unattend*.xml`, `Sysprep\unattend.xml`, "PasswordNeverExpires"} {
		if !strings.Contains(s, want) {
			t.Errorf("setup.ps1 lacks %s", want)
		}
	}
	if strings.Index(s, "glov-guest.exe") > strings.Index(s, "powershell.msi") {
		t.Error("PowerShell 7 is installed before the Guest Service")
	}
}
