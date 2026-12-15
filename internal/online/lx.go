package online

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"trackferry/internal/lx"
)

// LX is 洛雪 (LX Music) driven by the js 音源 people upload: the search is the server's own —
// the platforms' public endpoints, in 洛雪's songInfo shape — and the address comes from a
// script, tried in the order the page shows them. Scripts are what turn a song the platforms
// keep for members into something that plays, so this source only exists while there is one.
type LX struct {
	M      *lx.Manager
	Client *http.Client // asks the platforms, through the usual guard
}

// Name implements Source.
func (*LX) Name() string { return "lx" }

// Label implements Labeled: the name people know it by.
func (*LX) Label() string { return "洛雪" }

// Kind implements Labeled.
func (*LX) Kind() string { return "lx" }

// Brand implements Labeled.
func (*LX) Brand() string { return "" }

// SearchBudget implements SlowSource: five platforms are asked at once, and the scripts that
// answer may take a while.
func (*LX) SearchBudget() time.Duration { return 4500 * time.Millisecond }

// ResolveBudget implements ResolveSource: a script tries several services in turn, and the
// first one can be slow. Eight seconds is enough for the usual chain without holding a
// voice lookup back for long when there is no address to be had.
func (*LX) ResolveBudget() time.Duration { return 8 * time.Second }

// Search implements Source: every platform is asked at once, answers are kept in the fixed
// order of preference rather than whoever replied first.
func (l *LX) Search(ctx context.Context, q string) ([]Candidate, error) {
	q = strings.Join(strings.Fields(q), " ")
	if q == "" {
		return nil, nil
	}
	_, size := pageOf(ctx)
	if size <= 0 {
		size = 12
	}
	platforms := lx.Platforms
	answers := make([][]Candidate, len(platforms))
	errs := make([]error, len(platforms))
	var wg sync.WaitGroup
	for i, p := range platforms {
		wg.Add(1)
		go func(i int, p string) {
			defer wg.Done()
			answers[i], errs[i] = l.searchOne(ctx, p, q, size)
		}(i, p)
	}
	wg.Wait()

	var out []Candidate
	var firstErr error
	for i := range platforms {
		if errs[i] != nil {
			if firstErr == nil {
				firstErr = errs[i]
			}
			continue
		}
		out = append(out, answers[i]...)
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func (l *LX) searchOne(ctx context.Context, platform, q string, size int) ([]Candidate, error) {
	songs, err := lx.Search(ctx, l.Client, platform, q, size)
	if err != nil {
		return nil, err
	}
	out := make([]Candidate, 0, len(songs))
	for _, s := range songs {
		id := stringOf(s["id"])
		if id == "" {
			continue
		}
		meta, err := json.Marshal(s)
		if err != nil {
			continue
		}
		d := duration(s["interval"])
		c := Candidate{
			Source:     "lx",
			ID:         platform + "_" + id,
			Title:      stringOf(s["name"]),
			Artist:     stringOf(s["singer"]),
			Album:      stringOf(s["albumName"]),
			Duration:   d,
			DurationMS: d.Milliseconds(),
			Note:       lx.PlatformName(platform),
			Meta:       meta,
		}
		if img := stringOf(s["img"]); img != "" {
			c.Cover = CoverID(img)
		}
		out = append(out, c)
	}
	return out, nil
}

// Resolve implements Source: the scripts are asked, in order, for an address.
func (l *LX) Resolve(ctx context.Context, c Candidate) (string, error) {
	platform, song, err := l.song(c)
	if err != nil {
		return "", err
	}
	quality := "128k"
	if QualityOf(ctx) == High {
		quality = "320k"
	}
	if l.M == nil {
		return "", fmt.Errorf("%w（没有装洛雪服务）", ErrNoAudio)
	}
	u, err := l.M.Resolve(ctx, platform, song, quality)
	if err != nil {
		return "", fmt.Errorf("%w（%s）", ErrNoAudio, err.Error())
	}
	return u, nil
}

// Trust implements Trusted: a script's address is on whatever CDN it chose, which the usual
// guard would refuse and a probe would often mistake for a web page. The song's own length is
// what the stream is given, and the speaker asking for the bytes is the judge of them.
func (l *LX) Trust(_ context.Context, u string, c Candidate) (Stream, bool) {
	if u == "" || !strings.HasPrefix(u, "http") {
		return Stream{}, false
	}
	return Stream{URL: u, Duration: c.Duration}, true
}

// Fetch is the client used for a script's addresses: any host, public only.
func (l *LX) Fetch() *http.Client {
	if l.Client == nil {
		return Client()
	}
	return l.Client
}

// song reads a candidate back into the platform code and the songInfo a script expects.
func (l *LX) song(c Candidate) (string, map[string]any, error) {
	platform, _, _ := strings.Cut(c.ID, "_")
	if platform == "" && len(c.Meta) == 0 {
		return "", nil, fmt.Errorf("%w（这条歌没有留下平台信息）", ErrNoAudio)
	}
	var song map[string]any
	if len(c.Meta) > 0 {
		if err := json.Unmarshal(c.Meta, &song); err != nil {
			return "", nil, fmt.Errorf("%w（这条歌的信息读不出来）", ErrNoAudio)
		}
	}
	if song == nil {
		song = map[string]any{"id": c.ID, "name": c.Title, "singer": c.Artist, "source": platform}
	}
	if s, ok := song["source"].(string); ok && s != "" {
		platform = s
	}
	if platform == "" {
		return "", nil, fmt.Errorf("%w（这条歌不知道来自哪个平台）", ErrNoAudio)
	}
	return platform, song, nil
}

func stringOf(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	}
	return ""
}

// duration reads 洛雪's "mm:ss".
func duration(v any) time.Duration {
	s := stringOf(v)
	if s == "" {
		return 0
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0
	}
	m, err1 := strconv.Atoi(parts[0])
	sec, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return 0
	}
	return time.Duration(m)*time.Minute + time.Duration(sec)*time.Second
}
