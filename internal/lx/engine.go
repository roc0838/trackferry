// Package lx runs 洛雪音乐 (LX Music) custom source scripts (js 音源) inside the server.
//
// A script is a plain .js file written for lx-music-desktop's 自定义音源 API: it registers
// `lx.on('request', …)` handlers and answers events of its own accord, mostly `musicUrl`
// (given a song, hand back a playable address). This package gives such a script the `lx`
// object it expects — request / send / on / utils / EVENT_NAMES / env / version — each in its
// own goja runtime, so one broken script cannot take the others down.
//
// Adapted from github.com/cxjava/open-xiaoai/pkg/lx-go (MIT, Copyright (c) 2024 Del Wang).
package lx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/buffer"
	"github.com/dop251/goja_nodejs/console"
	"github.com/dop251/goja_nodejs/eventloop"
	"github.com/dop251/goja_nodejs/require"
)

// scriptVersion / scriptEnv are what the real client announces to a script. A recent desktop
// version is named so that scripts take their full-feature branch (many of them trim
// themselves when `env` says mobile).
const (
	scriptVersion = "2.5.0"
	scriptEnv     = "electron"
)

// SourceMeta is what a script says one platform can do, as reported by
// `send(EVENT_NAMES.inited, { sources: {...} })`.
type SourceMeta struct {
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

func (m SourceMeta) Supports(action string) bool {
	for _, a := range m.Actions {
		if a == action {
			return true
		}
	}
	return false
}

// Engine is one script in its own runtime.
type Engine struct {
	Name string // the script's @name, or its file name

	log *slog.Logger

	loop     *eventloop.EventLoop
	ready    chan struct{}
	initErr  error
	initOnce sync.Once
	metaMu   sync.RWMutex
	events   map[string]any
	handlers map[string]goja.Value
}

// NewEngine loads a script. A script that throws while it is being loaded comes back as an
// error, so the caller can skip it and keep the others.
func NewEngine(log *slog.Logger, name, raw string) (*Engine, error) {
	loop := eventloop.NewEventLoop()
	loop.Start()

	e := &Engine{
		Name:     name,
		log:      log,
		loop:     loop,
		ready:    make(chan struct{}),
		events:   make(map[string]any),
		handlers: make(map[string]goja.Value),
	}

	loop.RunOnLoop(func(vm *goja.Runtime) {
		defer close(e.ready)
		defer func() {
			if r := recover(); r != nil {
				e.say("音源脚本初始化失败", "脚本", name, "原因", r)
				e.initErr = fmt.Errorf("脚本初始化时崩了：%v", r)
			}
		}()

		// require / Buffer / console so that a script written for Node finds what it looks for
		// (`typeof Buffer !== 'undefined'`, console.log …).
		reg := new(require.Registry)
		reg.Enable(vm)
		buffer.Enable(vm)
		console.Enable(vm)

		vm.Set("lx", map[string]any{
			"request": func(call goja.FunctionCall) goja.Value { return requestAsync(vm, loop, e.log, call) },
			"send": func(call goja.FunctionCall) goja.Value {
				if len(call.Arguments) >= 2 {
					e.metaMu.Lock()
					e.events[call.Argument(0).String()] = call.Argument(1).Export()
					e.metaMu.Unlock()
				}
				return nil
			},
			"on": func(call goja.FunctionCall) goja.Value {
				e.handlers[call.Argument(0).String()] = call.Argument(1)
				return nil
			},
			"EVENT_NAMES": map[string]string{
				"request":     "request",
				"inited":      "inited",
				"updateAlert": "updateAlert",
			},
			"env":     scriptEnv,
			"version": scriptVersion,
			"utils":   newJSUtils(vm),
			// Some scripts re-read their own header comments at run time (an @cookie or an
			// @url they were given), so the source itself is handed over.
			"currentScriptInfo": map[string]any{"name": name, "rawScript": raw},
		})
		vm.Set("globalThis", vm.GlobalObject())
		// The sources in the wild give up on a slow address with setTimeout, so the timers are
		// part of what they are given.
		installTimers(vm, loop, e.log)

		if _, err := vm.RunString(raw); err != nil {
			e.initErr = err
		}
	})

	<-e.readyOrTimeout()
	if e.initErr != nil {
		e.Close()
		return nil, e.initErr
	}
	return e, nil
}

// initTimeout is how long a script is given to come up: a script that asks the network for
// something while loading must not hold the server.
const initTimeout = 20 * time.Second

func (e *Engine) readyOrTimeout() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		select {
		case <-e.ready:
		case <-time.After(initTimeout):
			e.initErr = fmt.Errorf("脚本 %d 秒还没起来", int(initTimeout/time.Second))
		}
		close(done)
	}()
	return done
}

// Sources is what the script said each platform can do: {平台: 能力}.
func (e *Engine) Sources() map[string]SourceMeta {
	out := map[string]SourceMeta{}
	payload, ok := e.EventPayload("inited")
	if !ok {
		return out
	}
	inited, ok := payload.(map[string]any)
	if !ok {
		return out
	}
	raw, ok := inited["sources"].(map[string]any)
	if !ok {
		return out
	}
	for platform, v := range raw {
		meta := SourceMeta{Name: platform}
		if m, ok := v.(map[string]any); ok {
			if n, ok := m["name"].(string); ok {
				meta.Name = n
			}
			if actions, ok := m["actions"].([]any); ok {
				for _, a := range actions {
					if s, ok := a.(string); ok {
						meta.Actions = append(meta.Actions, s)
					}
				}
			}
		}
		out[platform] = meta
	}
	return out
}

// Supports reports whether the script claims an action (musicUrl, search…) on a platform.
func (e *Engine) Supports(platform, action string) bool {
	meta, ok := e.Sources()[platform]
	return ok && meta.Supports(action)
}

func (e *Engine) EventPayload(name string) (any, bool) {
	if e == nil {
		return nil, false
	}
	e.metaMu.RLock()
	defer e.metaMu.RUnlock()
	v, ok := e.events[name]
	return v, ok
}

func (e *Engine) Close() {
	if e == nil || e.loop == nil {
		return
	}
	e.initOnce.Do(func() { e.loop.Stop() })
}

func (e *Engine) say(msg string, args ...any) {
	if e.log != nil {
		e.log.Warn(msg, args...)
	}
}

// runOnLoop is RunOnLoop with a safety net: a script may throw anything, and the callbacks run
// on the loop's own goroutine — an unrecovered panic there would take the whole server down
// instead of failing one lookup.
func runOnLoop(loop *eventloop.EventLoop, log *slog.Logger, name string, fn func(vm *goja.Runtime)) {
	loop.RunOnLoop(func(vm *goja.Runtime) {
		defer func() {
			if r := recover(); r != nil {
				if log != nil {
					log.Warn("音源脚本回调崩了", "回调", name, "原因", r, "栈", string(debug.Stack()))
				}
			}
		}()
		fn(vm)
	})
}

// Call runs the script's handler for an event and waits for its answer. A handler that is an
// async function is waited for as well: its promise is followed until it settles.
func (e *Engine) Call(ctx context.Context, event string, payload any) (any, error) {
	type answer struct {
		v   any
		err error
	}
	ch := make(chan answer, 1)

	runOnLoop(e.loop, e.log, "call:"+event, func(vm *goja.Runtime) {
		handlerVal, ok := e.handlers[event]
		if !ok || handlerVal == nil {
			ch <- answer{nil, fmt.Errorf("脚本没有处理 %s", event)}
			return
		}
		fn, ok := goja.AssertFunction(handlerVal)
		if !ok {
			ch <- answer{nil, fmt.Errorf("%s 绑定到的不是函数", event)}
			return
		}
		res, err := fn(goja.Undefined(), vm.ToValue(payload))
		if err != nil {
			ch <- answer{nil, err}
			return
		}
		promise, ok := res.Export().(*goja.Promise)
		if !ok {
			ch <- answer{res.Export(), nil}
			return
		}
		switch promise.State() {
		case goja.PromiseStateFulfilled:
			ch <- answer{promise.Result().Export(), nil}
		case goja.PromiseStateRejected:
			ch <- answer{nil, fmt.Errorf("脚本拒绝了请求：%s", jsMessage(promise.Result()))}
		default:
			obj := res.ToObject(vm)
			then, ok := goja.AssertFunction(obj.Get("then"))
			if !ok {
				ch <- answer{nil, fmt.Errorf("脚本返回了等不到的 Promise")}
				return
			}
			fulfilled := func(call goja.FunctionCall) goja.Value {
				ch <- answer{call.Argument(0).Export(), nil}
				return goja.Undefined()
			}
			rejected := func(call goja.FunctionCall) goja.Value {
				ch <- answer{nil, fmt.Errorf("脚本拒绝了请求：%s", jsMessage(call.Argument(0)))}
				return goja.Undefined()
			}
			if _, err := then(obj, vm.ToValue(fulfilled), vm.ToValue(rejected)); err != nil {
				ch <- answer{nil, err}
			}
		}
	})

	select {
	case a := <-ch:
		return a.v, a.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// requestAsync is `lx.request(url, options[, callback])`. A script either hands in a callback —
// `(err, resp)`, which is what the sources in the wild do — or waits for the promise; both get
// `{statusCode, headers, body}` and neither may block the runtime's own goroutine while the
// address answers, so the work happens on a goroutine and comes back through the loop.
func requestAsync(vm *goja.Runtime, loop *eventloop.EventLoop, log *slog.Logger, call goja.FunctionCall) goja.Value {
	_url, options := "", call.Argument(1).Export()
	cb, hasCallback := goja.AssertFunction(call.Argument(2))

	switch a := call.Argument(0).Export().(type) {
	case string:
		_url = a
	case map[string]any:
		_url, _ = a["url"].(string)
	}

	method := http.MethodGet
	timeout := 15 * time.Second
	headers := map[string]string{}
	var body string
	if obj, ok := options.(map[string]any); ok {
		if m, ok := obj["method"].(string); ok && m != "" {
			method = strings.ToUpper(m)
		}
		switch t := obj["timeout"].(type) {
		case int64:
			if t > 0 {
				timeout = time.Duration(t) * time.Millisecond
			}
		case int:
			if t > 0 {
				timeout = time.Duration(t) * time.Millisecond
			}
		case float64:
			if t > 0 {
				timeout = time.Duration(t) * time.Millisecond
			}
		}
		if hs, ok := obj["headers"].(map[string]any); ok {
			for k, v := range hs {
				headers[k] = fmt.Sprint(v)
			}
		}
		if b, ok := obj["body"].(string); ok {
			body = b
		}
		if b, ok := obj["form"].(string); ok && body == "" {
			body = b
		}
	}

	var promise *goja.Promise
	var resolve, reject func(any) error
	if !hasCallback {
		promise, resolve, reject = vm.NewPromise()
	}

	go func() {
		defer func() {
			if r := recover(); r != nil && log != nil {
				log.Warn("音源脚本请求崩了", "地址", _url, "原因", r)
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		reply := func(data map[string]any, failure string) {
			runOnLoop(loop, log, "request-answer", func(vm *goja.Runtime) {
				if hasCallback {
					if failure != "" {
						cb(vm.ToValue(vm.NewGoError(errors.New(failure)))) // (err)
						return
					}
					cb(goja.Undefined(), vm.ToValue(data)) // (err, resp)
					return
				}
				if failure != "" {
					reject(vm.ToValue(failure))
					return
				}
				resolve(vm.ToValue(data))
			})
		}

		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, _url, rd)
		if err != nil {
			reply(nil, err.Error())
			return
		}
		req.Header.Set("User-Agent", userAgentOf())
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := (&http.Client{Timeout: timeout}).Do(req)
		if err != nil {
			reply(nil, err.Error())
			return
		}
		defer resp.Body.Close()
		data, _ := readAll(resp.Body, maxScriptBody)

		hs := make(map[string]string, len(resp.Header))
		for k, v := range resp.Header {
			hs[k] = strings.Join(v, ", ")
		}
		reply(map[string]any{"statusCode": resp.StatusCode, "headers": hs, "body": string(data)}, "")
	}()

	if promise == nil {
		return goja.Undefined()
	}
	return vm.ToValue(promise)
}

// jsMessage digs a sentence out of whatever a script rejected with.
func jsMessage(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return "没有给出原因"
	}
	if m, ok := v.Export().(map[string]any); ok {
		if msg, ok := m["message"]; ok {
			if s := strings.TrimSpace(fmt.Sprint(msg)); s != "" {
				return s
			}
		}
	}
	if s, ok := v.Export().(string); ok && s != "" {
		return s
	}
	return v.String()
}

// installTimers gives a script setTimeout / clearTimeout / setInterval / clearInterval. Each
// firing is posted back onto the runtime's own loop, the only goroutine that may touch it.
func installTimers(vm *goja.Runtime, loop *eventloop.EventLoop, log *slog.Logger) {
	var mu sync.Mutex
	next := 1
	timers := map[int]*time.Timer{}

	arm := func(call goja.FunctionCall, repeat bool) goja.Value {
		fn, ok := goja.AssertFunction(call.Argument(0))
		if !ok {
			return goja.Undefined()
		}
		ms := call.Argument(1).ToInteger()
		if ms < 0 {
			ms = 0
		}
		every := time.Duration(ms) * time.Millisecond

		mu.Lock()
		id := next
		next++
		mu.Unlock()

		var fire func()
		fire = func() {
			runOnLoop(loop, log, "timer", func(vm *goja.Runtime) {
				if !repeat {
					mu.Lock()
					delete(timers, id)
					mu.Unlock()
				}
				defer func() {
					if r := recover(); r != nil && log != nil {
						log.Warn("音源脚本的定时器崩了", "原因", r)
					}
				}()
				_, _ = fn(goja.Undefined())
			})
		}
		var t *time.Timer
		if repeat {
			t = time.AfterFunc(every, func() {
				fire()
				mu.Lock()
				still := timers[id] == t
				mu.Unlock()
				if still && every > 0 {
					t.Reset(every)
				}
			})
		} else {
			t = time.AfterFunc(every, fire)
		}
		mu.Lock()
		timers[id] = t
		mu.Unlock()
		return vm.ToValue(id)
	}

	clear := func(call goja.FunctionCall) goja.Value {
		id := int(call.Argument(0).ToInteger())
		mu.Lock()
		if t, ok := timers[id]; ok {
			t.Stop()
			delete(timers, id)
		}
		mu.Unlock()
		return goja.Undefined()
	}

	vm.Set("setTimeout", func(call goja.FunctionCall) goja.Value { return arm(call, false) })
	vm.Set("setInterval", func(call goja.FunctionCall) goja.Value { return arm(call, true) })
	vm.Set("clearTimeout", clear)
	vm.Set("clearInterval", clear)
}
