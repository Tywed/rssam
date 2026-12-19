package smotrim

import (
	"fmt"
	"testing"
	"time"
)

func TestNewNuxtBrandScopedVideos(t *testing.T) {
	for _, tt := range []struct{ key, kind string }{{"brand-episodes-67725:variant", "episode"}, {"brand-67725-plots-page-1", "plot"}} {
		body := fmt.Sprintf(`<script type="application/json">[{"data":1},["ShallowReactive",2],{"brand-67725-v":3,%q:4,"brand-episodes-999":5},{"title":6,"originalTitle":7},{"list":8},{"list":19},"Brand","original",[9],{"publicId":10,"title":11,"type":12,"airDate":13,"brand":14,"pictures":15},123,"Video",%q,"2026-12-18T21:10:57+0300",{"id":16,"title":6},{"splashscreen":17},67725,{"large":18},"https://example.com/image.jpg",[20],{"publicId":21,"title":22},999,"Other"]</script>`, tt.key, tt.kind)
		items, title, err := extractBrandHTML([]byte(body), time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), tt.kind, 10, "67725")
		if err != nil || len(items) != 1 || items[0].PublicID != 123 || items[0].BrandID != 67725 || items[0].PublishedAt.IsZero() || items[0].Thumbnail != "https://example.com/image.jpg" || title != "Brand" {
			t.Fatalf("%s items=%+v title=%q err=%v", tt.kind, items, title, err)
		}
		if _, _, err = extractBrandHTML([]byte(body), time.Now(), tt.kind, 10, "888"); err == nil {
			t.Fatal("wrong brand accepted")
		}
	}
}
