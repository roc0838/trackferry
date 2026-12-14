import { useCallback, useEffect, useRef, useState } from 'react';
import { api, ApiError, type CacheStatus, type FillStatus, type LxState, type Quality, type SourceHealth } from '../api';
import { clock } from '../copy';
import { size } from './Storage';
import { openSetting, Setting, WavesIcon, type Light } from './Setting';
import { Netease } from './Netease';
import { SourceIcon } from './SourceIcon';
import { ms, stopLabel } from '../route';



export function Sources({ onLight }: { onLight: (l: Light) => void }) {
  const [sources, setSources] = useState<SourceHealth[]>([]);
  const [error, setError] = useState<string | null>(null);
  const [quality, setQuality] = useState<Quality | null>(null);
  const [fill, setFill] = useState<FillStatus | null>(null);
  const load = useCallback(() => api.library().then((r) => { setSources(r.sources ?? []); setQuality(r.quality ?? null); setFill(r.fill ?? null); }).catch((e) => setError((e as ApiError).message)), []);
  useEffect(() => { load(); }, [load]);
  const set = async (s: SourceHealth, on: boolean) => {
    try {
      setSources((await api.setSource(s.source, on)).sources);
      setError(null);
    } catch (e) {
      setError((e as ApiError).message);
    }
  };
  const [cache, setCache] = useState<CacheStatus | null>(null);
  useEffect(() => { api.cache().then(setCache).catch(() => {}); }, []); // not there: nothing to show
  const on = sources.filter((s) => s.enabled).length;
  const down = (s: SourceHealth) => s.enabled && (s.open_until_ms ?? 0) > Date.now();
  const light: Light | null = !sources.length ? null : sources.some(down) ? 'warn' : on ? 'ok' : 'off';
  useEffect(() => { if (light) onLight(light); }, [light, onLight]);
  return (
    <Setting id="sources" icon={<WavesIcon />} title="在线音源" says="曲库没有的歌到这里找，排在前面的优先" light={light ?? 'off'} state={sources.length ? on ? `启用 ${on} 个` : '都关着' : undefined}>
      <ul className="sources">
        {sources.map((s, i) => {
          const all = s.ok + s.failed;
          return (
            <li key={s.source} className={s.enabled ? '' : 'off'}>
              <span className="source-no num">{i + 1}</span>
              <SourceIcon name={s.source} />
              <span className="source-state"><b>{stopLabel[s.source]}</b>{s.source === 'netease' && s.enabled && !down(s) && !s.last_error ? <Netease /> : <small>{!s.enabled ? '已关闭' : down(s) ? <span className="bad">连续失败，{clock(s.open_until_ms!).slice(0, 5)} 后再试</span> : s.last_at_ms ? `上次 ${clock(s.last_at_ms).slice(0, 5)}` : '启动后还没用过'}{s.last_error && s.enabled ? `，${s.last_error}` : ''}</small>}</span>
              <span className="source-time num">{s.enabled && s.last_at_ms ? ms(s.last_ms) : ''}</span>
              <span className="source-rate">{all > 0 && <><i><i style={{ width: `${s.ok / all * 100}%` }} /></i><small className="num">{s.ok} / {all}</small></>}</span>
              <label className="switch"><input type="checkbox" role="switch" checked={s.enabled} onChange={(e) => set(s, e.target.checked)} aria-label={`使用${stopLabel[s.source]}`} /><span /></label>
            </li>
          );
        })}
      </ul>
      <LxScripts onChanged={load} />
      {quality && (
        <div className="kept">
          <div><b>在线音质</b><small>{quality === 'high' ? '要最高' : '省流量'}。和本机播放器、音箱的音质放在一起，在“音质”里改</small></div>
          <button className="btn btn-small btn-quiet" onClick={() => { openSetting('quality'); requestAnimationFrame(() => document.getElementById('set-quality')?.scrollIntoView({ behavior: 'smooth', block: 'start' })); }}>去改</button>
        </div>
      )}
      {fill && (
        <div className="kept">
          <div><b>补全封面和歌词</b><small>{fill.on
            ? `到开着的平台上找同一首的封面和歌词${fill.running ? `，正在找，还剩 ${fill.left.toLocaleString('zh-CN')} 张专辑` : fill.missing ? `，还有 ${fill.missing.toLocaleString('zh-CN')} 首没有封面` : '，曲库都有封面了'}`
            : '关着：缺的封面显示占位图'}</small></div>
          <label className="switch"><input type="checkbox" role="switch" checked={fill.on} aria-label="补全封面和歌词" onChange={async (e) => {
            const on = e.target.checked;
            try { setFill((await api.setFill(on)).fill); } catch (err) { setError((err as ApiError).message); }
          }} /><span /></label>
        </div>
      )}
      {cache && (
        <div className="kept">
          <div><b>听过的歌留一份</b><small>{cache.on ? <>已存 <span className="num">{cache.songs}</span> 首，{size(cache.bytes)}{cache.fallback ? '；选的位置写不进去，暂放在另一处' : ''}</> : '关着：每次都从线上取'}</small></div>
          <span className="kept-acts">
          <button className="btn btn-small btn-quiet" onClick={() => { openSetting('storage'); requestAnimationFrame(() => document.getElementById('set-storage')?.scrollIntoView({ behavior: 'smooth', block: 'start' })); }}>去看看</button>
          <label className="switch"><input type="checkbox" role="switch" checked={cache.on} aria-label="听过的歌留一份" onChange={async (e) => {
            const on = e.target.checked;
            try { setCache(await api.setCacheSongs(on)); } catch (err) { setError((err as ApiError).message); }
          }} /><span /></label>
          </span>
        </div>
      )}
      {error && <p className="field-error">{error}</p>}
    </Setting>
  );
}

/** 音源脚本：上传到洛雪服务的 js 音源，排在前面的先搜、先播。 */
function LxScripts({ onChanged }: { onChanged: () => void }) {
  const [state, setState] = useState<LxState | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [uploading, setUploading] = useState(false);
  const [from, setFrom] = useState<number | null>(null);
  const file = useRef<HTMLInputElement>(null);

  useEffect(() => { api.lxScripts().then(setState).catch(() => {}); }, []);
  const scripts = state?.scripts ?? [];

  const upload = async (f: File) => {
    setUploading(true);
    try {
      const code = await f.text();
      setState(await api.lxAddScript(f.name.replace(/\.js$/i, ''), code));
      setError(null);
      onChanged();
    } catch (e) {
      setError((e as ApiError).message);
    } finally {
      setUploading(false);
      if (file.current) file.current.value = '';
    }
  };

  const put = async (id: string, on: boolean) => {
    try { setState(await api.lxSetScript(id, on)); setError(null); onChanged(); } catch (e) { setError((e as ApiError).message); }
  };
  const drop = async (id: string) => {
    try { setState(await api.lxRemoveScript(id)); setError(null); onChanged(); } catch (e) { setError((e as ApiError).message); }
  };
  const move = async (to: number) => {
    if (from === null || from === to) return;
    const ids = scripts.map((s) => s.id);
    const [moved] = ids.splice(from, 1);
    ids.splice(to, 0, moved);
    setFrom(null);
    try { setState(await api.lxOrderScripts(ids)); setError(null); } catch (e) { setError((e as ApiError).message); }
  };

  return (
    <div className="lx-scripts">
      <div className="lx-head">
        <div>
          <b>音源脚本</b>
          <small>上传 js 音源，由 TrackFerry 内置的洛雪服务解析；关掉的脚本不参与搜索。按住左边的 ⋮⋮ 上下拖动，排在前面的先搜、先播。</small>
        </div>
        <button className="btn btn-small btn-quiet" disabled={uploading} onClick={() => file.current?.click()}>
          {uploading ? '正在上传' : '上传脚本'}
        </button>
        <input ref={file} type="file" accept=".js,text/javascript,application/javascript" hidden
          onChange={(e) => { const f = e.target.files?.[0]; if (f) upload(f); }} />
      </div>
      {scripts.length > 0 && (
        <ul className="lx-list">
          {scripts.map((s, i) => (
            <li key={s.id} className={`lx-row${s.enabled ? '' : ' off'}${from === i ? ' moving' : ''}`} draggable
              onDragStart={() => setFrom(i)}
              onDragOver={(e) => e.preventDefault()}
              onDrop={() => move(i)}
              onDragEnd={() => setFrom(null)}>
              <span className="lx-drag" aria-hidden="true">⋮⋮</span>
              <SourceIcon name="lx" />
              <span className="lx-name">
                <b>{s.name}</b>
                <small>{s.error ? <span className="bad">{s.error}</span> : s.enabled ? `可用 · ${Object.keys(s.platforms ?? {}).length} 个平台` : '已关闭'}</small>
              </span>
              <button className="btn btn-small btn-quiet" onClick={() => drop(s.id)}>删除</button>
              <label className="switch"><input type="checkbox" role="switch" checked={s.enabled} aria-label={`使用${s.name}`} onChange={(e) => put(s.id, e.target.checked)} /><span /></label>
            </li>
          ))}
        </ul>
      )}
      {error && <p className="field-error">{error}</p>}
    </div>
  );
}
