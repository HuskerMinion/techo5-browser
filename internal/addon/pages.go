package addon

import (
	"net/url"
	"strconv"
	"strings"
)

// YouTubeURL is YouTube's TV app; YouTubeSearch adds a search to it.
const YouTubeURL = "https://www.youtube.com/tv"

// YouTubeSearch is the TV app opened on a search for q.
func YouTubeSearch(q string) string {
	q = strings.TrimSpace(q)
	if q == "" {
		return YouTubeURL
	}
	if r := []rune(q); len(r) > MaxSearch {
		q = string(r[:MaxSearch])
	}
	return YouTubeURL + "#/search?q=" + url.QueryEscape(q)
}

// The longest address opened and search made; addon.json allows no more from Home Assistant, and an
// address passed on a command line has to stay short.
const (
	MaxAddress = 2048
	MaxSearch  = 200
)

// MaxPages is how many pages can be saved, each a name and an address, in the add-on's settings.
const MaxPages = 5

// Page is a saved page.
type Page struct {
	Name string
	URL  string
}

// PageNameKey and PageURLKey are the settings' keys for saved page i (1 to MaxPages).
func PageNameKey(i int) string { return "page" + strconv.Itoa(i) + "_name" }
func PageURLKey(i int) string  { return "page" + strconv.Itoa(i) + "_url" }

// PagesFrom reads the saved pages from the add-on's settings: those with both a name and an http or
// https address, in order.
func PagesFrom(settings map[string]any) []Page {
	var pages []Page
	for i := 1; i <= MaxPages; i++ {
		name, _ := settings[PageNameKey(i)].(string)
		addr, _ := settings[PageURLKey(i)].(string)
		name, addr = strings.TrimSpace(name), strings.TrimSpace(addr)
		if name == "" || !WebAddress(addr) {
			continue
		}
		pages = append(pages, Page{Name: name, URL: addr})
	}
	return pages
}

// WebAddress says whether s is an http or https address with a host.
func WebAddress(s string) bool {
	if len(s) > MaxAddress {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// Find is the saved page called name, as it might be said: any case, with or without "the" before it
// or "page" after it. "YouTube" is always there.
func Find(pages []Page, name string) (Page, bool) {
	want := spoken(name)
	if want == "" {
		return Page{}, false
	}
	for _, p := range pages {
		if spoken(p.Name) == want {
			return p, true
		}
	}
	if want == "youtube" {
		return Page{Name: "YouTube", URL: YouTubeURL}, true
	}
	return Page{}, false
}

func spoken(s string) string {
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	s = strings.TrimRight(s, ".!?")
	s = strings.TrimPrefix(s, "the ")
	s = strings.TrimSuffix(s, " page")
	return strings.TrimSpace(s)
}
