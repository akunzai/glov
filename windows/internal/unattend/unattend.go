// Package unattend writes what makes Windows Setup install a Windows VM by
// itself: its answer file, and the script it runs at the first sign-in. Both
// match what the macOS edition installs.
package unattend

import (
	"bytes"
	_ "embed"
	"encoding/xml"
	"fmt"
	"maps"
	"slices"
	"strings"
	"text/template"
)

// The defaults of glov vm create for a Windows VM, as on macOS.
const (
	DefaultLanguage = "en-US"
	DefaultEdition  = "Professional"
)

// Label is the volume label the first sign-in finds the setup script by.
const Label = "UNATTEND"

// The files on the unattend image.
const (
	AnswerFile          = "autounattend.xml"
	ScriptFile          = "setup.ps1"
	GuestFile           = "glov-guest.exe"
	PowerShellInstaller = "powershell.msi"
)

// Guest files Script leaves: DoneMarker last, or FailedMarker with the
// failing step and error; its transcript is LogFile.
const (
	DoneMarker   = `C:\glov-setup.done`
	FailedMarker = `C:\glov-setup.failed`
	LogFile      = `C:\glov-setup.log`
)

// Script is run at the first sign-in, from the unattend image.
//
//go:embed setup.ps1
var Script []byte

//go:embed autounattend.xml.tmpl
var answerFile string

var answerTemplate = template.Must(template.New("autounattend").Parse(answerFile))

// editions are the Windows editions glov installs: the image name Setup
// selects and Microsoft's generic install key for it, which does not
// activate.
var editions = map[string]struct{ image, key string }{
	"Professional": {"Windows 11 Pro", "VK7JG-NPHTM-C97JM-9MPGT-3V66T"},
	"Core":         {"Windows 11 Home", "YTMG3-N6DKC-DKB77-7M9GH-8HVX7"},
}

// Edition is the media catalog's spelling of name, in any case.
func Edition(name string) (string, error) {
	for e := range editions {
		if strings.EqualFold(e, name) {
			return e, nil
		}
	}
	return "", fmt.Errorf("cannot install edition %s: use %s", name, strings.Join(slices.Sorted(maps.Keys(editions)), " or "))
}

// LanguageTag spells tag as Windows does, zh-TW for zh-tw; other shapes are
// left alone.
func LanguageTag(tag string) string {
	lang, region, ok := strings.Cut(tag, "-")
	if !ok || len(region) != 2 {
		return tag
	}
	return strings.ToLower(lang) + "-" + strings.ToUpper(region)
}

// inputLocale is the keyboards: US first, then the language's own.
func inputLocale(language string) string {
	switch strings.ToLower(language) {
	case "en-us":
		return "0409:00000409"
	case "zh-tw":
		return "0409:00000409;0404:00000404"
	}
	return "0409:00000409;" + language
}

// Answers is what the answer file sets.
type Answers struct {
	Language string // a LanguageTag
	Edition  string // as Edition spells it
	TimeZone string // a Windows time zone ID
	Password string // the glov account's
}

// AnswerFile is Windows Setup's answer file for a. It holds the password.
func (a Answers) AnswerFile() ([]byte, error) {
	e, ok := editions[a.Edition]
	if !ok {
		return nil, fmt.Errorf("unknown edition %q", a.Edition)
	}
	values := map[string]string{
		"Language": a.Language, "InputLocale": inputLocale(a.Language), "TimeZone": a.TimeZone,
		"ImageName": e.image, "ProductKey": e.key, "Password": a.Password,
	}
	for k, v := range values {
		var b bytes.Buffer
		if err := xml.EscapeText(&b, []byte(v)); err != nil {
			return nil, err
		}
		values[k] = b.String()
	}
	var out bytes.Buffer
	err := answerTemplate.Execute(&out, values)
	return out.Bytes(), err
}
