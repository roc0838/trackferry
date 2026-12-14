package api

import (
	"net/http"

	"trackferry/internal/lx"
	"trackferry/internal/online"
)

// lxScripts is what the page shows of the js 音源: the list, each one's switch, and what it
// said it can do.
func (s *Server) lxScripts(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.lxState())
}

func (s *Server) lxState() map[string]any {
	out := map[string]any{"scripts": []lx.Script{}, "active": false}
	if s.Lx == nil {
		return out
	}
	out["scripts"] = s.Lx.List()
	out["active"] = s.Lx.Active()
	if s.Router != nil && s.Router.Online != nil {
		out["sources"] = s.Router.Online.Health()
	}
	return out
}

// lxAddScript keeps an uploaded script. The file is read in the page and posted as text; a
// script that cannot start is refused with the reason, so nothing broken is kept.
func (s *Server) lxAddScript(w http.ResponseWriter, r *http.Request) {
	if s.Lx == nil {
		writeError(w, http.StatusServiceUnavailable, "no_lx", "这个版本还没装洛雪服务")
		return
	}
	var in struct {
		Name string `json:"name"`
		Code string `json:"code"`
	}
	if !readJSONLimit(w, r, &in, 5<<20) {
		return
	}
	if _, err := s.Lx.Add(in.Name, in.Code); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "lx_script", err.Error())
		return
	}
	s.syncLx()
	s.Log.Info("洛雪　加了音源脚本", "脚本", in.Name)
	writeJSON(w, http.StatusOK, s.lxState())
}

// lxEditScript turns one script on or off.
func (s *Server) lxEditScript(w http.ResponseWriter, r *http.Request) {
	if s.Lx == nil {
		writeError(w, http.StatusServiceUnavailable, "no_lx", "这个版本还没装洛雪服务")
		return
	}
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Enabled == nil {
		writeError(w, http.StatusBadRequest, "bad_request", "要说开还是关")
		return
	}
	if err := s.Lx.SetEnabled(r.PathValue("id"), *in.Enabled); err != nil {
		writeError(w, http.StatusNotFound, "no_script", err.Error())
		return
	}
	s.syncLx()
	writeJSON(w, http.StatusOK, s.lxState())
}

// lxOrderScripts puts them in the order they are tried in.
func (s *Server) lxOrderScripts(w http.ResponseWriter, r *http.Request) {
	if s.Lx == nil {
		writeError(w, http.StatusServiceUnavailable, "no_lx", "这个版本还没装洛雪服务")
		return
	}
	var in struct {
		IDs []string `json:"ids"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.Lx.SetOrder(in.IDs); err != nil {
		writeError(w, http.StatusConflict, "lx_order", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.lxState())
}

// lxDeleteScript forgets one, file and all.
func (s *Server) lxDeleteScript(w http.ResponseWriter, r *http.Request) {
	if s.Lx == nil {
		writeError(w, http.StatusServiceUnavailable, "no_lx", "这个版本还没装洛雪服务")
		return
	}
	if err := s.Lx.Remove(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, "no_script", err.Error())
		return
	}
	s.syncLx()
	writeJSON(w, http.StatusOK, s.lxState())
}

// syncLx puts 洛雪 among the online sources while some script is on, and takes it out when the
// last one goes: without a script there is nothing it could play.
func (s *Server) syncLx() {
	if s.Lx == nil || s.Router == nil || s.Router.Online == nil {
		return
	}
	if s.Lx.Active() {
		s.Router.Online.Put(&online.LX{M: s.Lx, Client: online.Client()})
		return
	}
	s.Router.Online.Drop("lx")
}
