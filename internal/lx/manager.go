package lx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Script is one js 音源 on disk, as the page shows it.
type Script struct {
	ID        string              `json:"id"`
	Name      string              `json:"name"`
	Enabled   bool                `json:"enabled"`
	AddedAt   int64               `json:"added_at"`
	Size      int                 `json:"size,omitempty"`
	Error     string              `json:"error,omitempty"`     // why it did not load
	Platforms map[string][]string `json:"platforms,omitempty"` // platform → what it can do
}

// Manager keeps the scripts people uploaded, in the order they put them: the first one that
// answers for a platform is the one used. Each script runs in its own runtime.
type Manager struct {
	dir   string // where the .js files live
	index string // the list: id, name, order, switch
	log   *slog.Logger

	mu     sync.Mutex
	items  []*item
	loadMu sync.Mutex // one script is started at a time
}

type item struct {
	Script
	file   string
	engine *Engine
}

// indexFile is what is kept on disk: no code, only where each script is and how it stands.
type indexFile struct {
	Scripts []kept `json:"scripts"`
}

type kept struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	File    string `json:"file"`
	Enabled bool   `json:"enabled"`
	AddedAt int64  `json:"added_at"`
}

// Open reads the list of scripts. There may be none yet.
func Open(dir, index string, log *slog.Logger) (*Manager, error) {
	m := &Manager{dir: dir, index: index, log: log}
	raw, err := os.ReadFile(index)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil {
		var f indexFile
		if json.Unmarshal(raw, &f) == nil {
			for _, k := range f.Scripts {
				m.items = append(m.items, &item{
					Script: Script{ID: k.ID, Name: k.Name, Enabled: k.Enabled, AddedAt: k.AddedAt},
					file:   k.File,
				})
			}
		}
	}
	return m, nil
}

// Count is how many scripts there are.
func (m *Manager) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.items)
}

// Active reports whether at least one script is on: the 洛雪 source is worth offering only then.
func (m *Manager) Active() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, it := range m.items {
		if it.Enabled {
			return true
		}
	}
	return false
}

// List is the scripts as the page shows them, with what each one said it can do.
func (m *Manager) List() []Script {
	m.mu.Lock()
	items := append([]*item(nil), m.items...)
	m.mu.Unlock()

	out := make([]Script, 0, len(items))
	for _, it := range items {
		s := it.Script
		if st, err := os.Stat(filepath.Join(m.dir, it.file)); err == nil {
			s.Size = int(st.Size())
		}
		if it.engine != nil {
			s.Platforms = capabilities(it.engine)
		}
		out = append(out, s)
	}
	return out
}

func capabilities(e *Engine) map[string][]string {
	srcs := e.Sources()
	if len(srcs) == 0 {
		return nil
	}
	out := make(map[string][]string, len(srcs))
	for p, meta := range srcs {
		out[p] = meta.Actions
	}
	return out
}

// Add keeps a script and tries it. A script that cannot even start is refused with the reason,
// so the page can say why instead of keeping something that never works.
func (m *Manager) Add(name, code string) (Script, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return Script{}, errors.New("脚本是空的")
	}
	if len(code) > 4<<20 {
		return Script{}, errors.New("脚本太大了（超过 4 MB）")
	}
	// The script's own @name wins: that is what its author calls it.
	label := parseName(code)
	if label == "" {
		label = strings.TrimSpace(strings.TrimSuffix(name, ".js"))
	}
	if label == "" {
		label = "未命名音源"
	}

	id := newID()
	file := id + ".js"
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return Script{}, err
	}
	if err := os.WriteFile(filepath.Join(m.dir, file), []byte(code), 0o600); err != nil {
		return Script{}, err
	}

	eng, err := NewEngine(m.log, label, code)
	if err != nil {
		os.Remove(filepath.Join(m.dir, file))
		return Script{}, fmt.Errorf("%s 跑不起来：%w", label, err)
	}

	it := &item{
		Script: Script{ID: id, Name: label, Enabled: true, AddedAt: time.Now().UnixMilli(), Size: len(code)},
		file:   file,
		engine: eng,
	}
	it.Platforms = capabilities(eng)

	m.mu.Lock()
	m.items = append(m.items, it)
	err = m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return Script{}, err
	}
	if m.log != nil {
		m.log.Info("洛雪　加了音源脚本", "脚本", label, "能做什么", it.Platforms)
	}
	return it.Script, nil
}

// Remove forgets a script: its file, its runtime, its place in the order.
func (m *Manager) Remove(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, it := range m.items {
		if it.ID != id {
			continue
		}
		if it.engine != nil {
			it.engine.Close()
			it.engine = nil
		}
		os.Remove(filepath.Join(m.dir, it.file))
		m.items = append(m.items[:i], m.items[i+1:]...)
		if m.log != nil {
			m.log.Info("洛雪　删了音源脚本", "脚本", it.Name)
		}
		return m.saveLocked()
	}
	return errors.New("没有这个脚本")
}

// SetEnabled turns one script on or off. Switched back on, it is started again from its file.
func (m *Manager) SetEnabled(id string, on bool) error {
	m.mu.Lock()
	if _, ok := m.find(id); !ok {
		m.mu.Unlock()
		return errors.New("没有这个脚本")
	}
	it, _ := m.find(id)
	it.Enabled = on
	need := on && it.engine == nil
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if need {
		m.start(it)
	}
	return nil
}

// SetOrder puts the scripts in the order given, which is the order they are tried in.
func (m *Manager) SetOrder(ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(ids) != len(m.items) {
		return errors.New("脚本刚变过，刷新后再排")
	}
	byID := map[string]*item{}
	for _, it := range m.items {
		byID[it.ID] = it
	}
	out := make([]*item, 0, len(ids))
	for _, id := range ids {
		it, ok := byID[id]
		if !ok {
			return errors.New("脚本刚变过，刷新后再排")
		}
		out = append(out, it)
	}
	m.items = out
	return m.saveLocked()
}

// Load starts every script that is switched on. Called once at startup, from a goroutine: a
// slow script must not hold the server up.
func (m *Manager) Load() {
	m.mu.Lock()
	items := append([]*item(nil), m.items...)
	m.mu.Unlock()
	for _, it := range items {
		if it.Enabled {
			m.start(it)
		}
	}
	if n := len(items); n > 0 && m.log != nil {
		m.log.Info("洛雪　音源脚本已加载", "共", n)
	}
}

// start runs a script if it is not running yet.
func (m *Manager) start(it *item) {
	m.loadMu.Lock()
	defer m.loadMu.Unlock()

	m.mu.Lock()
	if it.engine != nil {
		m.mu.Unlock()
		return
	}
	path := filepath.Join(m.dir, it.file)
	name := it.Name
	m.mu.Unlock()

	raw, err := os.ReadFile(path)
	var eng *Engine
	if err == nil {
		eng, err = NewEngine(m.log, name, string(raw))
	}

	m.mu.Lock()
	if err != nil {
		it.Error = err.Error()
		if m.log != nil {
			m.log.Warn("洛雪　音源脚本没起来", "脚本", name, "原因", err)
		}
	} else {
		it.engine = eng
		it.Error = ""
		it.Platforms = capabilities(eng)
	}
	m.mu.Unlock()
}

// Resolve asks the scripts, in order, for a playable address of one song; the first address
// wins, and a script that fails is passed over for the next. The failures are put together for
// the page, since "nothing played" says little on its own.
func (m *Manager) Resolve(ctx context.Context, platform string, song map[string]any, quality string) (string, error) {
	m.mu.Lock()
	items := append([]*item(nil), m.items...)
	m.mu.Unlock()

	var tried int
	var why []string
	for _, it := range items {
		if !it.Enabled {
			continue
		}
		it = m.running(it)
		if it == nil || it.engine == nil || !it.engine.Supports(platform, "musicUrl") {
			continue
		}
		tried++
		answer, err := it.engine.Call(ctx, "request", map[string]any{
			"action": "musicUrl",
			"source": platform,
			"info":   map[string]any{"type": quality, "musicInfo": song},
		})
		if err != nil {
			why = append(why, it.Name+"："+err.Error())
			continue
		}
		if u := address(answer); u != "" {
			return u, nil
		}
		why = append(why, it.Name+"：没给出地址")
	}
	if tried == 0 {
		if m.log != nil {
			title, _ := song["name"].(string)
			m.log.Warn("洛雪　取直链失败", "平台", PlatformName(platform), "歌名", title, "音质", quality, "原因", "没有支持这个平台的脚本")
		}
		return "", fmt.Errorf("还没有能解析%s的脚本", PlatformName(platform))
	}
	if m.log != nil {
		title, _ := song["name"].(string)
		m.log.Warn("洛雪　取直链失败", "平台", PlatformName(platform), "歌名", title, "音质", quality, "原因", strings.Join(why, "；"))
	}
	return "", fmt.Errorf("%s", strings.Join(why, "；"))
}

// running is it with its runtime started.
func (m *Manager) running(it *item) *item {
	m.mu.Lock()
	running := it.engine != nil
	m.mu.Unlock()
	if running {
		return it
	}
	m.start(it)
	m.mu.Lock()
	defer m.mu.Unlock()
	if it.engine == nil {
		return nil
	}
	return it
}

// Supports reports whether some script that is on says it can turn a platform's songs into
// addresses.
func (m *Manager) Supports(platform string) bool {
	m.mu.Lock()
	items := append([]*item(nil), m.items...)
	m.mu.Unlock()
	for _, it := range items {
		if !it.Enabled || it.engine == nil {
			continue
		}
		if it.engine.Supports(platform, "musicUrl") {
			return true
		}
	}
	return false
}

// Close stops every runtime.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, it := range m.items {
		if it.engine != nil {
			it.engine.Close()
			it.engine = nil
		}
	}
}

func (m *Manager) find(id string) (*item, bool) {
	for _, it := range m.items {
		if it.ID == id {
			return it, true
		}
	}
	return nil, false
}

func (m *Manager) saveLocked() error {
	f := indexFile{Scripts: make([]kept, 0, len(m.items))}
	for _, it := range m.items {
		f.Scripts = append(f.Scripts, kept{ID: it.ID, Name: it.Name, File: it.file, Enabled: it.Enabled, AddedAt: it.AddedAt})
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.index), 0o700); err != nil {
		return err
	}
	tmp := m.index + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.index)
}

var nameRe = regexp.MustCompile(`(?m)^\s*[*/]*\s*@name\s+(.+?)\s*$`)

// parseName reads `@name` out of a script's header comment, the way 洛雪 does.
func parseName(code string) string {
	head := code
	if len(head) > 4096 {
		head = head[:4096]
	}
	if m := nameRe.FindStringSubmatch(head); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func newID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// address pulls the address out of what a script answered: a bare string, or {url: …}.
func address(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case map[string]any:
		if u, ok := x["url"].(string); ok {
			return strings.TrimSpace(u)
		}
	}
	return ""
}
