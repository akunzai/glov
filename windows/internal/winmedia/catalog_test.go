package winmedia

import (
	"strings"
	"testing"
)

const sum = "8CEAB2838F8E90180AC7490E8752157FB05588CB"

const catalog = `<?xml version="1.0"?><MCT><Catalogs><Catalog><PublishedMedia><Files>
<File id=""><FileName>a.esd</FileName><LanguageCode>en-us</LanguageCode><Edition>Professional</Edition><Architecture>ARM64</Architecture><Size>1</Size><Sha1>1111111111111111111111111111111111111111</Sha1><FilePath>http://dl.delivery.mp.microsoft.com/arm.esd</FilePath></File>
<File id=""><FileName>b.esd</FileName><LanguageCode>en-us</LanguageCode><Edition>Professional</Edition><Architecture>x64</Architecture><Size>4680320173</Size><Sha1>` + sum + `</Sha1><FilePath>http://dl.delivery.mp.microsoft.com/x64.esd</FilePath><Key /></File>
<File id=""><FileName>b.esd</FileName><LanguageCode>en-us</LanguageCode><Edition>Core</Edition><Architecture>x64</Architecture><Size>4680320173</Size><Sha1>` + sum + `</Sha1><FilePath>http://dl.delivery.mp.microsoft.com/x64.esd</FilePath></File>
<File id=""><FileName>c.esd</FileName><LanguageCode>de-de</LanguageCode><Edition>Core</Edition><Architecture>x64</Architecture><Size>2</Size><Sha1>` + sum + `</Sha1><FilePath>http://microsoft.com.example.net/x64.esd</FilePath></File>
<File id=""><FileName>d.esd</FileName><LanguageCode>fr-fr</LanguageCode><Edition>Core</Edition><Architecture>x64</Architecture><Size>2</Size><Sha1>..\..\x</Sha1><FilePath>http://dl.delivery.mp.microsoft.com/x64.esd</FilePath></File>
</Files></PublishedMedia></Catalog></Catalogs></MCT>`

func TestSelectTakesTheHostsArchitecture(t *testing.T) {
	files, err := parseCatalog(strings.NewReader(catalog))
	if err != nil {
		t.Fatal(err)
	}
	f, err := selectESD(files, "EN-US", "professional")
	if err != nil {
		t.Fatal(err)
	}
	if f.URL != "http://dl.delivery.mp.microsoft.com/x64.esd" || f.Size != 4680320173 || f.SHA1 != strings.ToLower(sum) || f.Edition != "Professional" {
		t.Fatalf("selected %+v", f)
	}
	for _, tc := range []struct{ language, edition, want string }{
		{"xx-XX", "Core", "it has de-de, en-us, fr-fr"},
		{"en-US", "Education", "editions: Core, Professional"},
		{"de-DE", "Core", "only Microsoft's servers"},
		{"fr-FR", "Core", "no SHA-1"},
	} {
		if _, err := selectESD(files, tc.language, tc.edition); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("select %s %s = %v, want %q", tc.language, tc.edition, err, tc.want)
		}
	}
}

func TestABrokenCatalogIsAnError(t *testing.T) {
	for _, s := range []string{"", "<MCT/>", "<MCT><File>", "an error page"} {
		if files, err := parseCatalog(strings.NewReader(s)); err == nil {
			t.Errorf("parseCatalog(%q) = %v", s, files)
		}
	}
}

func TestImageIndexFindsTheEditionsImage(t *testing.T) {
	const info = "WIM Information:\nPath:           x.esd\nImage Count:    9\n\nIndex:                  1\nName:                   Windows Setup Media\n\n" +
		"Index:                  2\nName:                   Microsoft Windows PE (amd64)\nEdition ID:             WindowsPE\n\n" +
		"Index:                  4\nEdition ID:             Core\n\nIndex:                  9\nEdition ID:             Professional\n"
	if got, err := imageIndex(info, "professional"); err != nil || got != "9" {
		t.Fatalf("imageIndex = %q, %v", got, err)
	}
	if _, err := imageIndex(info, "Education"); err == nil || !strings.Contains(err.Error(), "Core, Professional") {
		t.Fatalf("imageIndex of a missing edition = %v", err)
	}
}
