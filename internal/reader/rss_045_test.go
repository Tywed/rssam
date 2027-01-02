package reader

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestRSSRelativeLinksKeepLegacyIdentity(t *testing.T) {
	doc := `<rss version="2.0"><channel><title>T</title><item><title>a</title><link>/news/a</link><enclosure url="media/a.mp3" type="audio/mpeg" length="10"/></item></channel></rss>`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/dir/feed", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(doc))
	}))
	defer ts.Close()
	f := NewRSSFetcher(ts.Client(), "", nil, "")
	res, err := f.Fetch(context.Background(), ts.URL+"/redirect", "", "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	e := res.Entries[0]
	if e.URL != ts.URL+"/news/a" || len(e.Enclosures) != 1 || e.Enclosures[0].URL != ts.URL+"/dir/media/a.mp3" {
		t.Fatalf("entry=%+v", e)
	}
}
func TestRSSDiscoveryUTF16WithHTMLContentType(t *testing.T) {
	doc := `<?xml version="1.0" encoding="UTF-16"?><rss version="2.0"><channel><title>T</title></channel></rss>`
	var b []byte
	b = append(b, 0xff, 0xfe)
	for _, x := range utf16.Encode([]rune(doc)) {
		var v [2]byte
		binary.LittleEndian.PutUint16(v[:], x)
		b = append(b, v[:]...)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(b)
	}))
	defer ts.Close()
	d, err := NewRSSFetcher(ts.Client(), "", nil, "").Discover(context.Background(), ts.URL, false, false)
	if err != nil || d.Title != "T" {
		t.Fatalf("discovery=%+v err=%v", d, err)
	}
}
func TestRSSValidatorsAuthoritative(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "304") {
			w.WriteHeader(304)
			return
		}
		_, _ = w.Write([]byte(sampleRSS))
	}))
	defer ts.Close()
	f := NewRSSFetcher(ts.Client(), "", nil, "")
	a, err := f.FetchWith(context.Background(), FetchParams{FeedURL: ts.URL})
	if err != nil || !a.ValidatorsAuthoritative {
		t.Fatalf("200 %+v %v", a, err)
	}
	b, err := f.FetchWith(context.Background(), FetchParams{FeedURL: ts.URL, BodyHash: a.BodyHash})
	if err != nil || !b.NotModified || !b.ValidatorsAuthoritative {
		t.Fatalf("200 same %+v %v", b, err)
	}
	c, err := f.FetchWith(context.Background(), FetchParams{FeedURL: ts.URL + "?304"})
	if err != nil || !c.NotModified || c.ValidatorsAuthoritative {
		t.Fatalf("304 %+v %v", c, err)
	}
}
