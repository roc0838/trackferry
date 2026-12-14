package lx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The search half of a lookup: the platforms' own public endpoints, asked here rather than by a
// script. Almost every 洛雪 script in the wild implements `musicUrl` only — it takes a song
// another search found and turns it into an address — so the search has to come from the
// server. The shape of what comes back is the one those scripts expect: 洛雪's songInfo.

// Platforms is the order a search asks them in, and the codes a script names.
var Platforms = []string{"wy", "tx", "kw", "kg", "mg"}

// PlatformNames are what people call them.
var PlatformNames = map[string]string{
	"wy": "网易云", "tx": "QQ音乐", "kw": "酷我", "kg": "酷狗", "mg": "咪咕", "all": "全部",
}

// PlatformName is the name to show for a platform code; the code itself when unknown.
func PlatformName(p string) string {
	if n, ok := PlatformNames[p]; ok {
		return n
	}
	return p
}

var (
	htmlTagRe   = regexp.MustCompile(`<[^>]*>`)
	searchLimit = 20
)

// Search asks one platform for songs, in 洛雪's songInfo shape (name, singer, source, id,
// interval, meta…).
func Search(ctx context.Context, c *http.Client, platform, keyword string, limit int) ([]map[string]any, error) {
	if limit <= 0 {
		limit = searchLimit
	}
	if limit > 50 {
		limit = 50
	}
	var (
		list []map[string]any
		err  error
	)
	switch platform {
	case "wy":
		list, err = searchWY(ctx, c, keyword, limit)
	case "tx":
		list, err = searchTX(ctx, c, keyword, limit)
	case "kw":
		list, err = searchKW(ctx, c, keyword, limit)
	case "kg":
		list, err = searchKG(ctx, c, keyword, limit)
	case "mg":
		list, err = searchMG(ctx, c, keyword, limit)
	default:
		return nil, fmt.Errorf("不支持在 %s 上搜索", platform)
	}
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("没有搜到")
	}
	if len(list) > limit {
		list = list[:limit]
	}
	return list, nil
}

func ask(ctx context.Context, c *http.Client, method, u string, body []byte, headers map[string]string, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", scriptUserAgent)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("平台答了 %d", resp.StatusCode)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("平台给的内容读不懂：%w", err)
	}
	return nil
}

func cleanText(s string) string {
	return strings.TrimSpace(html.UnescapeString(htmlTagRe.ReplaceAllString(s, "")))
}

func interval(sec int) string {
	if sec < 0 {
		sec = 0
	}
	return fmt.Sprintf("%02d:%02d", sec/60, sec%60)
}

func anyStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatInt(int64(t), 10)
	case json.Number:
		return t.String()
	}
	return ""
}

// ---- 网易云 ----
func searchWY(ctx context.Context, c *http.Client, keyword string, limit int) ([]map[string]any, error) {
	q := url.Values{"s": {keyword}, "type": {"1"}, "offset": {"0"}, "total": {"true"}, "limit": {strconv.Itoa(limit)}}
	var r struct {
		Result struct {
			Songs []struct {
				ID      int64  `json:"id"`
				Name    string `json:"name"`
				Dur     int    `json:"duration"`
				Artists []struct {
					Name string `json:"name"`
				} `json:"artists"`
				Album struct {
					Name string `json:"name"`
				} `json:"album"`
			} `json:"songs"`
		} `json:"result"`
	}
	if err := ask(ctx, c, http.MethodGet, "https://music.163.com/api/search/get/web?"+q.Encode(), nil,
		map[string]string{"Referer": "https://music.163.com/"}, &r); err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(r.Result.Songs))
	for _, s := range r.Result.Songs {
		names := make([]string, 0, len(s.Artists))
		for _, a := range s.Artists {
			names = append(names, a.Name)
		}
		id := strconv.FormatInt(s.ID, 10)
		out = append(out, map[string]any{
			"name": s.Name, "singer": strings.Join(names, "、"), "albumName": s.Album.Name,
			"source": "wy", "id": id, "songmid": id, "interval": interval(s.Dur / 1000),
			"meta": map[string]any{"wy": map[string]any{"id": id, "url_id": id, "lyric_id": id}},
		})
	}
	return out, nil
}

// ---- QQ 音乐 ----
func searchTX(ctx context.Context, c *http.Client, keyword string, limit int) ([]map[string]any, error) {
	payload, _ := json.Marshal(map[string]any{
		"comm": map[string]any{"ct": "19", "cv": "1859", "uin": "0"},
		"req": map[string]any{
			"method": "DoSearchForQQMusicDesktop",
			"module": "music.search.SearchCgiService",
			"param":  map[string]any{"query": keyword, "num_per_page": limit, "page_num": 1, "search_type": 0},
		},
	})
	var r struct {
		Req struct {
			Data struct {
				Body struct {
					Song struct {
						List []struct {
							ID       int64  `json:"id"`
							Mid      string `json:"mid"`
							Name     string `json:"name"`
							Interval int    `json:"interval"`
							Singer   []struct {
								Name string `json:"name"`
							} `json:"singer"`
							Album struct {
								Name string `json:"name"`
								Mid  string `json:"mid"`
							} `json:"album"`
							File struct {
								MediaMid string `json:"media_mid"`
							} `json:"file"`
						} `json:"list"`
					} `json:"song"`
				} `json:"body"`
			} `json:"data"`
		} `json:"req"`
	}
	if err := ask(ctx, c, http.MethodPost, "https://u.y.qq.com/cgi-bin/musicu.fcg", payload,
		map[string]string{"Content-Type": "application/json", "Referer": "https://y.qq.com/"}, &r); err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, s := range r.Req.Data.Body.Song.List {
		names := make([]string, 0, len(s.Singer))
		for _, a := range s.Singer {
			names = append(names, a.Name)
		}
		songID := strconv.FormatInt(s.ID, 10)
		out = append(out, map[string]any{
			"name": s.Name, "singer": strings.Join(names, "、"), "albumName": s.Album.Name,
			"source": "tx", "id": s.Mid, "songmid": s.Mid, "songId": songID, "strMediaMid": s.File.MediaMid,
			"albumMid": s.Album.Mid, "interval": interval(s.Interval),
			"meta": map[string]any{"tx": map[string]any{"id": s.Mid, "songId": songID}},
		})
	}
	return out, nil
}

// ---- 酷我 ----
func searchKW(ctx context.Context, c *http.Client, keyword string, limit int) ([]map[string]any, error) {
	q := url.Values{"all": {keyword}, "pn": {"0"}, "rn": {strconv.Itoa(limit)}}
	for k, v := range map[string]string{
		"client": "kt", "ft": "music", "cluster": "0", "strategy": "2012", "encoding": "utf8",
		"rformat": "json", "vermerge": "1", "mobi": "1", "issubtitle": "1", "show_copyright_off": "1",
		"newver": "1", "vipver": "1",
	} {
		q.Set(k, v)
	}
	var r struct {
		List []struct {
			ID       string `json:"MUSICRID"`
			Name     string `json:"SONGNAME"`
			Artist   string `json:"ARTIST"`
			Album    string `json:"ALBUM"`
			Duration string `json:"DURATION"`
			Pic      string `json:"web_albumpic_short"`
		} `json:"abslist"`
	}
	if err := ask(ctx, c, http.MethodGet, "http://search.kuwo.cn/r.s?"+q.Encode(), nil, nil, &r); err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, s := range r.List {
		mid := strings.TrimPrefix(s.ID, "MUSIC_")
		if mid == "" {
			continue
		}
		dur, _ := strconv.Atoi(s.Duration)
		out = append(out, map[string]any{
			"name": cleanText(s.Name), "singer": strings.ReplaceAll(cleanText(s.Artist), "&", "、"),
			"albumName": cleanText(s.Album), "source": "kw", "id": mid, "songmid": mid,
			"interval": interval(dur), "meta": map[string]any{"kw": map[string]any{"id": mid}},
		})
	}
	return out, nil
}

// ---- 酷狗 ----
func searchKG(ctx context.Context, c *http.Client, keyword string, limit int) ([]map[string]any, error) {
	q := url.Values{"keyword": {keyword}, "page": {"1"}, "pagesize": {strconv.Itoa(limit)}, "userid": {"0"},
		"platform": {"WebFilter"}, "filter": {"2"}, "iscorrection": {"1"}, "privilege_filter": {"0"}, "area_code": {"1"}}
	var r struct {
		Data struct {
			Lists []struct {
				Name     string `json:"SongName"`
				Singer   string `json:"SingerName"`
				Album    string `json:"AlbumName"`
				Duration int    `json:"Duration"`
				FileHash string `json:"FileHash"`
				AlbumID  any    `json:"AlbumID"`
				EMixSong any    `json:"EMixSongID"`
			} `json:"lists"`
		} `json:"data"`
	}
	if err := ask(ctx, c, http.MethodGet, "https://songsearch.kugou.com/song_search_v2?"+q.Encode(), nil, nil, &r); err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, s := range r.Data.Lists {
		if s.FileHash == "" {
			continue
		}
		out = append(out, map[string]any{
			"name": cleanText(s.Name), "singer": cleanText(s.Singer), "albumName": cleanText(s.Album),
			"source": "kg", "id": s.FileHash, "songmid": s.FileHash, "hash": s.FileHash,
			"albumId": anyStr(s.AlbumID), "interval": interval(s.Duration),
			"meta": map[string]any{"kg": map[string]any{"hash": s.FileHash, "albumId": anyStr(s.AlbumID), "id": anyStr(s.EMixSong)}},
		})
	}
	return out, nil
}

// ---- 咪咕 ----
func searchMG(ctx context.Context, c *http.Client, keyword string, limit int) ([]map[string]any, error) {
	q := url.Values{"text": {keyword}, "pageNo": {"1"}, "pageSize": {strconv.Itoa(limit)}, "searchSwitch": {`{"song":1}`}}
	var r struct {
		Data struct {
			Result []struct {
				ID          string `json:"id"`
				ContentID   string `json:"contentId"`
				CopyrightID string `json:"copyrightId"`
				Name        string `json:"name"`
				Singers     []struct {
					Name string `json:"name"`
				} `json:"singers"`
				Albums []struct {
					Name string `json:"name"`
				} `json:"albums"`
				ImgItems []struct {
					Img string `json:"img"`
				} `json:"imgItems"`
			} `json:"result"`
		} `json:"songResultData"`
	}
	if err := ask(ctx, c, http.MethodGet, "https://pd.musicapp.migu.cn/MIGUM3.0/v1.0/content/search_all.do?"+q.Encode(), nil,
		map[string]string{"Referer": "https://m.music.migu.cn/"}, &r); err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, s := range r.Data.Result {
		if s.ID == "" {
			continue
		}
		names := make([]string, 0, len(s.Singers))
		for _, a := range s.Singers {
			names = append(names, a.Name)
		}
		album, img := "", ""
		if len(s.Albums) > 0 {
			album = s.Albums[0].Name
		}
		if len(s.ImgItems) > 0 {
			img = s.ImgItems[0].Img
		}
		out = append(out, map[string]any{
			"name": s.Name, "singer": strings.Join(names, "、"), "albumName": album,
			"source": "mg", "id": s.ID, "songmid": s.ID, "copyrightId": s.CopyrightID,
			"contentId": s.ContentID, "img": img, "interval": "00:00",
			"meta": map[string]any{"mg": map[string]any{"id": s.ID, "copyrightId": s.CopyrightID, "contentId": s.ContentID}},
		})
	}
	return out, nil
}
