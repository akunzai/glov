// Package winmedia prepares what a Windows VM is installed from, in glovd's
// cache directory: Windows' install image, built from Microsoft's own media,
// and the PowerShell 7 installer.
//
//	<cache>\windows\<ESD SHA-1>\media.esd      as downloaded
//	<cache>\windows\<ESD SHA-1>\<edition>.iso  bootable, one per edition
//	<cache>\windows\wimlib-<version>\          the tool that reads ESDs
//	<cache>\windows\PowerShell-<version>-win-x64.msi
//
// Every one appears only when complete and checked, so the next VM uses it
// as it is. glov never hosts or mirrors any of them.
package winmedia

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// catalogURL is the Windows 11 Media Creation Tool's catalog, a cabinet
// holding products.xml. It is fetched over https, and the SHA-1 it lists for
// each ESD is what an ESD, served over http, is checked against.
const catalogURL = "https://go.microsoft.com/fwlink/?LinkId=2156292"

// Media is what a Windows VM is installed from.
type Media struct {
	// ISO is Windows' own bootable install image.
	ISO string
	// PowerShell is the PowerShell 7 installer.
	PowerShell string
}

// arch is the media glov installs: a Windows host runs guests of its own
// architecture, x64.
const arch = "x64"

// esd is one file of the catalog: a language's media with every edition's
// image, listed once per edition.
type esd struct {
	Language string `xml:"LanguageCode"`
	Edition  string
	Arch     string `xml:"Architecture"`
	Size     int64
	SHA1     string `xml:"Sha1"`
	URL      string `xml:"FilePath"`
}

// parseCatalog reads the files products.xml lists.
func parseCatalog(r io.Reader) ([]esd, error) {
	var files []esd
	d := xml.NewDecoder(r)
	for {
		t, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read the Windows catalog: %w", err)
		}
		if e, ok := t.(xml.StartElement); ok && e.Name.Local == "File" {
			var f esd
			if err := d.DecodeElement(&f, &e); err != nil {
				return nil, fmt.Errorf("read the Windows catalog: %w", err)
			}
			f.SHA1 = strings.ToLower(f.SHA1)
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return nil, errors.New("the Windows catalog lists no media")
	}
	return files, nil
}

var sha1Hex = regexp.MustCompile(`^[0-9a-f]{40}$`)

// selectESD returns the media for language and edition, in any case.
func selectESD(files []esd, language, edition string) (esd, error) {
	var languages, editions []string
	for _, f := range files {
		if !strings.EqualFold(f.Arch, arch) {
			continue
		}
		languages = append(languages, strings.ToLower(f.Language))
		if !strings.EqualFold(f.Language, language) {
			continue
		}
		editions = append(editions, f.Edition)
		if !strings.EqualFold(f.Edition, edition) {
			continue
		}
		if !sha1Hex.MatchString(f.SHA1) {
			return esd{}, fmt.Errorf("the Windows catalog has no SHA-1 for the %s media", language)
		}
		u, err := url.Parse(f.URL)
		if err != nil {
			return esd{}, fmt.Errorf("the Windows catalog: %w", err)
		}
		if !strings.HasSuffix(strings.ToLower(u.Hostname()), ".microsoft.com") {
			return esd{}, fmt.Errorf("refusing to download Windows from %s: only Microsoft's servers are used", u.Hostname())
		}
		return f, nil
	}
	list := func(s []string) string {
		slices.Sort(s)
		return strings.Join(slices.Compact(s), ", ")
	}
	if len(editions) == 0 {
		return esd{}, fmt.Errorf("Microsoft has no %s Windows media for language %s (it has %s)", arch, language, list(languages))
	}
	return esd{}, fmt.Errorf("Microsoft has no %s %s media for %s (editions: %s)", arch, edition, language, list(editions))
}

// imageIndex is the number of edition's image, from wimlib-imagex info.
func imageIndex(info, edition string) (string, error) {
	var index string
	var have []string
	for line := range strings.Lines(info) {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch v = strings.TrimSpace(v); strings.TrimSpace(k) {
		case "Index":
			if _, err := strconv.Atoi(v); err != nil {
				return "", fmt.Errorf("wimlib-imagex info: image index %q", v)
			}
			index = v
		case "Edition ID":
			if index != "" && strings.EqualFold(v, edition) {
				return index, nil
			}
			have = append(have, v)
		}
	}
	return "", fmt.Errorf("the Windows media have no %s image (they have %s)", edition, strings.Join(have, ", "))
}
