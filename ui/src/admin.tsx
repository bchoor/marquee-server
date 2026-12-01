// Overview, Scrub pictures, TVs and Settings: the server's own state, as in the
// approved mockup (LumenShell, LumenLayout cards, Lumen's Settings dialog).
import {
  ConnectionLogo,
  type ConnectionTest,
  DetailsTable,
  FactList,
  LumenConfirm,
  LumenConnection,
  LumenExpandList,
  LumenExpandRow,
  LumenLayout,
  NoteLine,
  SettingField,
  SettingIcon,
  type SettingsGroupDef,
  Tile,
  TileRow,
} from '@columenlabs/lumen-ui';
import { Button } from '@columenlabs/lumen-ui/ui/button';
import { Input } from '@columenlabs/lumen-ui/ui/input';
import { Progress } from '@columenlabs/lumen-ui/ui/progress';
import { Switch } from '@columenlabs/lumen-ui/ui/switch';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  BellIcon,
  GaugeIcon,
  ImagesIcon,
  InfoIcon,
  KeyRoundIcon,
  LogInIcon,
  PuzzleIcon,
  ServerIcon,
  TvIcon,
} from 'lucide-react';
import { useEffect, useRef, useState } from 'react';
import { ago, api, bytes, json } from './api';

/* ---------- data ---------- */

type Job = {
  key: string;
  title?: string;
  library: boolean;
  state: string;
  percent: number;
  queue?: number;
  intervalS: number;
  count: number;
  bytes: number;
  sourceHost?: string;
  tookS?: number;
  error?: string;
  reusedFrom?: string;
  canAgain: boolean;
  updated: string;
  name?: string;
  fileBytes?: number;
  durationS?: number;
  tries?: number;
  engine?: number;
  created: string;
  finished?: string;
  passes?: Pass[];
  readBps?: number;
  picsPerS?: number;
  posS?: number;
};
type Pass = { name: string; done: number; total: number; tookS: number; running?: boolean; etaS?: number };
type ScrubReport = { running: number; queued: number; done: number; bytes: number; gpu: string; jobs: Job[] };
type TV = { name: string; app?: string; address?: string; lastSeen: string; live: boolean };
type Overview = {
  version: string;
  trakt?: { user?: string; watchlist?: number };
  library: { server: string; movies: number; shows: number }[];
  notes: { title: string; note: string }[] | null;
};
type Field = { set: boolean; source?: 'page' | 'env'; value?: string; ends?: string };
type Test = { ok: boolean; detail: string; at: string };
type Settings = {
  integrations: Record<string, { fields: Record<string, Field>; test?: Test }>;
  scrub: { streams: boolean; fine: boolean; intervalS: number; gpu: string; on: boolean };
  trakt: { signedIn: boolean; user?: string; pending?: { userCode: string; verificationUrl: string; expires: string }; error?: string };
};
type Server = { version: string; scrub?: { hwaccel?: string } };

const useScrub = () => useQuery({ queryKey: ['scrub'], queryFn: () => api<ScrubReport>('/admin/scrub'), refetchInterval: (q) => (q.state.data?.running ? 5_000 : 30_000) });
const useTVs = () => useQuery({ queryKey: ['tvs'], queryFn: () => api<{ tvs: TV[] }>('/admin/tvs').then((r) => r.tvs), refetchInterval: 60_000 });
const useOverview = () => useQuery({ queryKey: ['overview'], queryFn: () => api<Overview>('/admin/overview') });
const useSettings = () => useQuery({ queryKey: ['settings'], queryFn: () => api<Settings>('/admin/settings') });
const useServer = () => useQuery({ queryKey: ['server'], queryFn: () => api<Server>('/server.json') });

/** The warnings the Overview and the status bar show (MDBList has no key, …). */
export function useNotes() {
  return useOverview().data?.notes ?? [];
}

const gpuName = (gpu: string, driver?: string) => (gpu === 'vaapi' ? [driver, 'VA-API'].filter(Boolean).join(' · ') : 'None: the CPU decodes');
const setName = (s: number) => (s >= 60 ? 'One a minute' : `Every ${s} s`);
// a stream makes the one-a-minute set first (about 35 s), then fills in the fine set
const passes = (j: Job) => (j.library || j.intervalS >= 60 ? setName(j.intervalS) : `One a minute, then every ${j.intervalS} s`);
const stateName: Record<string, string> = { done: 'Done', queued: 'Queued', running: 'Running', partial: 'Running', failed: 'Failed', conflict: 'File changed', paused: 'Stopped', following: 'Same as another file' };
const passName: Record<string, string> = { coarse: 'One a minute', fine: 'Fine set', all: 'Pictures' };
/** 1:20:05 or 4:05: a time in the film. */
const filmTime = (s: number) => {
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), x = Math.floor(s % 60);
  return h ? `${h}:${String(m).padStart(2, '0')}:${String(x).padStart(2, '0')}` : `${m}:${String(x).padStart(2, '0')}`;
};
/** 45 s, 3 min 05 s, 1 h 02 min: how long something took or has left. */
const span = (s: number) => (s < 60 ? `${s} s` : s < 3600 ? `${Math.floor(s / 60)} min ${String(s % 60).padStart(2, '0')} s` : `${Math.floor(s / 3600)} h ${String(Math.floor((s % 3600) / 60)).padStart(2, '0')} min`);
const when = (at?: string) => (at && !at.startsWith('0001') ? new Date(at).toLocaleString() : '–');
const passLine = (p: Pass) =>
  [`${p.done.toLocaleString()} of ${p.total.toLocaleString()}`, p.total ? `${Math.floor((p.done * 100) / p.total)}%` : '', p.tookS ? `took ${span(p.tookS)}` : '', p.running ? (p.etaS ? `${span(p.etaS)} left` : 'working out time left') : '']
    .filter(Boolean)
    .join(' · ');
const jobTitle = (j: Job) => j.title || (j.library ? 'Library file' : 'Stream') + ` ${j.key.slice(3, 11)}`;

/* ---------- Scrub pictures ---------- */

function JobsTable({ jobs, picked, onPick, max }: { jobs: Job[]; picked?: string; onPick?: (k: string) => void; max?: number }) {
  if (!jobs.length) return <p className="p-4 text-muted-foreground text-sm">No scrub pictures yet. They are made when a TV plays something.</p>;
  return (
    <DetailsTable
      head={[
        { label: 'Title', grow: true },
        { label: 'Kind', hideOnPhone: true },
        { label: 'Pictures', hideOnPhone: true },
        { label: 'Progress' },
        { label: 'Size', right: true },
      ]}
      selected={picked}
      onSelect={onPick}
      rows={jobs.slice(0, max ?? jobs.length).map((j) => ({
        key: j.key,
        cells: [
          <span key="t" className="truncate" title={j.title}>{jobTitle(j)}</span>,
          j.library ? 'Library' : 'Stream',
          passes(j),
          <div key="p" className="flex w-36 items-center gap-2">
            <Progress value={j.percent} className="h-1.5 flex-1" />
            <span className={`w-16 truncate text-xs ${j.state === 'failed' ? 'text-destructive' : 'text-muted-foreground'}`}>
              {j.state === 'running' && j.percent > 0 && j.percent < 100 ? `${j.percent}%` : stateName[j.state] ?? j.state}
            </span>
          </div>,
          <span key="s" className="num">{bytes(j.bytes)}</span>,
        ],
      }))}
    />
  );
}

export function Pictures() {
  const q = useScrub();
  const srv = useServer();
  const qc = useQueryClient();
  const [picked, setPicked] = useState<string>();
  const jobs = q.data?.jobs ?? [];
  const j = jobs.find((x) => x.key === picked) ?? jobs[0];
  const stop = useMutation({ mutationFn: (k: string) => api(`/scrub/${k}`, { method: 'DELETE' }), onSettled: () => qc.invalidateQueries({ queryKey: ['scrub'] }) });
  const again = useMutation({ mutationFn: (k: string) => api(`/admin/scrub/${k}/again`, { method: 'POST' }), onSettled: () => qc.invalidateQueries({ queryKey: ['scrub'] }) });
  useEffect(() => { stop.reset(); again.reset(); }, [j?.key]); // eslint-disable-line react-hooks/exhaustive-deps -- reset per job picked
  const busy = j && (j.state === 'running' || j.state === 'queued' || j.state === 'partial');
  return (
    <LumenLayout
      crumbs={[{ label: 'Scrub pictures' }]}
      meta={q.data ? `${q.data.running} running · ${q.data.queued} queued · ${q.data.done} done` : undefined}
      cards={[
        {
          id: 'list',
          title: 'Jobs',
          w: 4,
          kind: 'table',
          children: q.isError ? <p className="p-4 text-destructive text-sm">{(q.error as Error).message}</p> : <JobsTable jobs={jobs} picked={j?.key} onPick={setPicked} />,
        },
        ...(j
          ? [
              {
                id: 'one',
                title: jobTitle(j),
                w: 2,
                children: (
                  <div className="flex min-w-0 flex-col gap-3">
                    <FactList
                      facts={[
                        { label: 'File', value: j.name || '–', title: j.name },
                        { label: 'Kind', value: j.library ? 'Library' : 'Stream' },
                        { label: 'Size', value: bytes(j.fileBytes ?? 0) },
                        { label: 'Length', value: j.durationS ? filmTime(j.durationS) : '–' },
                        { label: 'Source host', value: j.sourceHost || '–' },
                        { label: 'State', value: `${stateName[j.state] ?? j.state}${j.tries && j.tries > 1 ? ` · try ${j.tries}` : ''}` },
                        { label: 'Pictures', value: `${passes(j)}${j.count ? ` · ${j.count.toLocaleString()}` : ''}` },
                        !!j.reusedFrom && { label: j.state === 'following' ? 'Following' : 'Reused from', value: (() => { const l = jobs.find((x) => x.key === j.reusedFrom); return l ? jobTitle(l) : j.reusedFrom; })() },
                        { label: 'Started', value: when(j.created) },
                        { label: 'Finished', value: when(j.finished) },
                        { label: 'Took', value: j.tookS ? span(j.tookS) : j.state === 'done' ? (j.reusedFrom ? 'Reused another file' : '–') : '…' },
                        { label: 'Engine', value: j.engine ? `v${j.engine}` : '–' },
                        { label: 'GPU', value: gpuName(q.data?.gpu ?? srv.data?.scrub?.hwaccel ?? 'none') },
                      ]}
                    />
                    {!!j.passes?.length && (
                      <FactList
                        facts={j.passes.map((p) => ({
                          label: passName[p.name] ?? p.name,
                          title: passLine(p),
                          value: (
                            <div className="flex min-w-0 flex-col gap-1">
                              <Progress value={p.total ? (p.done * 100) / p.total : 0} className="h-1.5" />
                              <span className="truncate text-muted-foreground text-xs">{passLine(p)}</span>
                            </div>
                          ),
                        }))}
                      />
                    )}
                    {j.state === 'running' || j.state === 'partial' ? (
                      <FactList
                        facts={[
                          { label: 'Read speed', value: j.readBps ? `${(j.readBps / 1e6).toFixed(1)} MB/s` : '–' },
                          { label: 'Decode speed', value: j.picsPerS ? `${j.picsPerS.toFixed(1)} pictures/s` : '–' },
                          { label: 'Position', value: j.posS ? `${filmTime(j.posS)}${j.durationS ? ` of ${filmTime(j.durationS)}` : ''}` : '–' },
                        ]}
                      />
                    ) : null}
                    {j.error && <NoteLine icon={InfoIcon} title="Last try failed." note={j.error} />}
                    {(stop.error || again.error) && <NoteLine icon={InfoIcon} title="Not done." note={((stop.error || again.error) as Error).message} />}
                    <div className="flex gap-2">
                      <Button size="sm" variant="outline" disabled={!busy || stop.isPending} onClick={() => stop.mutate(j.key)}>Stop</Button>
                      <Button size="sm" variant="outline" disabled={!!busy || !j.canAgain || again.isPending} onClick={() => again.mutate(j.key)} title={j.canAgain ? undefined : 'Play it on a TV to make its pictures again'}>
                        Make again
                      </Button>
                    </div>
                  </div>
                ),
              },
            ]
          : []),
      ]}
    />
  );
}

/* ---------- TVs ---------- */

function TvTable({ tvs }: { tvs: TV[] }) {
  if (!tvs.length) return <p className="p-4 text-muted-foreground text-sm">No TV has used this server yet.</p>;
  return (
    <DetailsTable
      head={[{ label: 'TV', grow: true }, { label: 'App' }, { label: 'Live updates', hideOnPhone: true }, { label: 'Last seen', right: true }]}
      rows={tvs.map((t) => ({
        key: t.name,
        cells: [t.name, t.app ? `v${t.app}` : '–', t.live ? 'Connected' : 'Idle', ago(t.lastSeen)],
      }))}
    />
  );
}

export function Tvs() {
  const q = useTVs();
  return (
    <LumenLayout
      crumbs={[{ label: 'TVs' }]}
      cards={[{ id: 'tvs', title: 'TVs that use this server', kind: 'table', children: q.isError ? <p className="p-4 text-destructive text-sm">{(q.error as Error).message}</p> : <TvTable tvs={q.data ?? []} /> }]}
    />
  );
}

/* ---------- Overview ---------- */

export function Overview() {
  const o = useOverview();
  const sc = useScrub();
  const tv = useTVs();
  const lib = o.data?.library ?? [];
  const movies = lib.reduce((n, l) => n + l.movies, 0);
  const shows = lib.reduce((n, l) => n + l.shows, 0);
  const films = sc.data?.jobs.length ?? 0;
  return (
    <LumenLayout
      crumbs={[{ label: 'Overview' }]}
      meta={o.data ? `Marquee Server ${o.data.version}` : undefined}
      cards={[
        {
          id: 'now',
          title: 'Right now',
          children: (
            <div className="flex flex-col gap-3">
              <TileRow>
                <Tile label="Trakt" value={o.data?.trakt?.user ?? 'Signed out'} caption={o.data?.trakt?.watchlist != null ? `${o.data.trakt.watchlist} on the watchlist` : 'Sign in under Settings'} />
                <Tile label="Library" value={lib.length ? `${movies.toLocaleString()} films` : 'None'} caption={lib.length ? `${shows.toLocaleString()} shows on ${lib.map((l) => l.server).join(' and ')}` : 'Add Jellyfin under Settings'} />
                <Tile label="Scrub pictures" value={`${sc.data?.running ?? 0} running`} caption={`${sc.data?.queued ?? 0} queued`} />
                <Tile label="Cache" value={bytes(sc.data?.bytes ?? 0)} caption={`${films} ${films === 1 ? 'file' : 'files'}`} />
              </TileRow>
              {(o.data?.notes ?? []).map((n) => <NoteLine key={n.title} icon={InfoIcon} title={n.title} note={n.note} />)}
              {o.isError && <NoteLine icon={InfoIcon} title="Could not read the server." note={(o.error as Error).message} />}
            </div>
          ),
        },
        { id: 'jobs', title: 'Scrub pictures', icon: ImagesIcon, kind: 'table', children: <JobsTable jobs={sc.data?.jobs ?? []} max={6} /> },
        { id: 'tvs', title: 'TVs', icon: TvIcon, kind: 'table', children: <TvTable tvs={tv.data ?? []} /> },
      ]}
    />
  );
}

/* ---------- Settings ---------- */

/** After a save the server restarts itself; wait until it answers again. */
async function restarted() {
  await new Promise((r) => setTimeout(r, 1500));
  for (let i = 0; i < 30; i++) {
    try {
      const r = await fetch('/healthz', { cache: 'no-store' });
      if (r.ok) return;
    } catch {
      /* still restarting */
    }
    await new Promise((r) => setTimeout(r, 1000));
  }
}

function useSave(id: string) {
  const qc = useQueryClient();
  return async (vals: Record<string, string>) => {
    await api(`/admin/settings/${id}`, json('PUT', vals, 30_000));
    await restarted();
    await qc.invalidateQueries();
  };
}

function useTest(id: string) {
  const qc = useQueryClient();
  return async () => {
    await api(`/admin/settings/${id}/test`, { method: 'POST', timeoutMs: 20_000 });
    await qc.invalidateQueries({ queryKey: ['settings'] });
  };
}

const asTest = (t?: Test): ConnectionTest | null => (t ? { at: t.at, ok: t.ok, detail: t.ok ? t.detail : null, error: t.ok ? null : t.detail } : null);
const isSet = (f?: Field) => !!f?.set;
const fromEnv = (fs: Field[]) => fs.some((f) => f.source === 'env') && !fs.some((f) => f.source === 'page');
const envNote = 'Set in the container. A value saved here wins over it.';

/** Tests each set integration once when Settings opens, so every row says whether it works. */
function useFirstTests(s?: Settings) {
  const qc = useQueryClient();
  const [done, setDone] = useState(false);
  useEffect(() => {
    if (!s || done) return;
    setDone(true);
    const ids = Object.entries(s.integrations)
      .filter(([id, v]) => id !== 'pictures' && !v.test && Object.values(v.fields).some((f) => f.set))
      .map(([id]) => id);
    Promise.all(ids.map((id) => api(`/admin/settings/${id}/test`, { method: 'POST', timeoutMs: 20_000 }).catch(() => null))).then(() =>
      qc.invalidateQueries({ queryKey: ['settings'] }),
    );
  }, [s, done, qc]);
}

function Trakt({ s }: { s: Settings }) {
  const qc = useQueryClient();
  const it = s.integrations.trakt;
  const id = it.fields.TRAKT_CLIENT_ID;
  const save = useSave('trakt');
  const test = useTest('trakt');
  const watch = useOverview().data?.trakt?.watchlist;
  const signed = s.trakt.signedIn;
  return (
    <LumenConnection
      id="trakt"
      name="Trakt"
      logo={<ConnectionLogo text="T" />}
      use={signed || !isSet(id) ? 'account' : 'app'}
      ways={[
        {
          id: 'account',
          label: 'Household account',
          icon: LogInIcon,
          info: 'One Trakt account for every TV. Home shows its watchlist, lists, picks and trending.',
          set: signed,
          ident: s.trakt.user,
          test: signed ? { at: Date.now(), ok: true, detail: `Signed in as ${s.trakt.user}${watch != null ? ` · ${watch} on the watchlist` : ''}` } : s.trakt.error ? { at: Date.now(), ok: false, error: s.trakt.error } : null,
          note: isSet(id) ? undefined : 'Add the app keys first.',
          signin: isSet(id)
            ? {
                provider: 'Trakt',
                start: async () => {
                  const p = await api<{ userCode: string; verificationUrl: string; expires: string }>('/trakt/signin', { method: 'POST' });
                  return { url: p.verificationUrl, device: { url: p.verificationUrl, code: p.userCode, expires_at: new Date(p.expires).getTime(), interval: 3 } };
                },
                poll: async () => {
                  const st = await api<Settings['trakt']>('/trakt/status');
                  if (st.signedIn) {
                    await qc.invalidateQueries();
                    return true;
                  }
                  if (st.error && !st.pending) throw new Error(st.error);
                  return false;
                },
              }
            : undefined,
          onTest: async () => qc.invalidateQueries(),
          onRemove: async () => {
            await api('/trakt/signin', { method: 'DELETE' });
            await qc.invalidateQueries();
          },
          removeTitle: 'Sign out of Trakt?',
          removeText: 'Trakt rows leave Home on every TV, apart from Trending.',
          removeLabel: 'Sign out',
        },
        {
          id: 'app',
          label: 'App keys',
          icon: KeyRoundIcon,
          info: 'The Client ID and Secret of a Trakt API app. The server signs in with them.',
          set: isSet(id),
          ident: id?.ends ? `••••${id.ends}` : undefined,
          test: asTest(it.test),
          note: fromEnv(Object.values(it.fields)) ? envNote : undefined,
          fields: [
            { id: 'TRAKT_CLIENT_ID', label: 'Client ID', secret: true },
            { id: 'TRAKT_CLIENT_SECRET', label: 'Client Secret', secret: true },
          ],
          getUrl: 'https://trakt.tv/oauth/applications',
          onSave: save,
          onTest: test,
          onRemove: () => save({ TRAKT_CLIENT_ID: '', TRAKT_CLIENT_SECRET: '' }),
        },
      ]}
    />
  );
}

function ServerConn({ s, id, name, info, prefix, getUrl }: { s: Settings; id: string; name: string; info: string; prefix: string; getUrl?: string }) {
  const it = s.integrations[id];
  const url = it.fields[`${prefix}_URL`];
  const key = it.fields[`${prefix}_API_KEY`];
  const save = useSave(id);
  const test = useTest(id);
  return (
    <LumenConnection
      id={id}
      name={name}
      logo={<ConnectionLogo text={name[0]} />}
      ways={[
        {
          id: 'server',
          label: 'Server and key',
          icon: ServerIcon,
          info,
          set: isSet(url) && isSet(key),
          ident: url?.value?.replace(/^https?:\/\//, ''),
          test: asTest(it.test),
          note: fromEnv([url, key].filter(Boolean) as Field[]) ? envNote : undefined,
          fields: [
            { id: `${prefix}_URL`, label: 'Address', placeholder: 'http://h4ultra.lan.homeyfy.com:8096' },
            { id: `${prefix}_API_KEY`, label: 'API key', secret: true },
          ],
          getUrl,
          onSave: save,
          onTest: test,
          onRemove: () => save({ [`${prefix}_URL`]: '', [`${prefix}_API_KEY`]: '' }),
        },
      ]}
    />
  );
}

function KeyConn({ s, id, name, env, label, url, info }: { s: Settings; id: string; name: string; env: string; label: string; url: string; info: string }) {
  const it = s.integrations[id];
  const f = it.fields[env];
  const save = useSave(id);
  const test = useTest(id);
  return (
    <LumenConnection
      id={id}
      name={name}
      logo={<ConnectionLogo text={name[0]} />}
      ways={[
        {
          id: 'key',
          label: 'API key',
          icon: KeyRoundIcon,
          info,
          set: isSet(f),
          ident: f?.ends ? `••••${f.ends}` : undefined,
          test: asTest(it.test),
          note: fromEnv([f]) ? envNote : undefined,
          fields: [{ id: env, label, secret: true }],
          getUrl: url,
          onSave: save,
          onTest: test,
          onRemove: () => save({ [env]: '' }),
        },
      ]}
    />
  );
}

function Integrations() {
  const q = useSettings();
  useFirstTests(q.data);
  if (q.isError) return <p className="text-destructive text-sm">{(q.error as Error).message}</p>;
  if (!q.data) return <p className="text-muted-foreground text-sm">Loading…</p>;
  const s = q.data;
  return (
    <LumenExpandList defaultOpen="trakt">
      <Trakt s={s} />
      <ServerConn s={s} id="jellyfin" name="Jellyfin" prefix="JELLYFIN" info="Your film and show library. Its files get scrub pictures made on the GPU." />
      <KeyConn s={s} id="tmdb" name="TMDB" env="TMDB_TOKEN" label="TMDB API key or read token" url="https://www.themoviedb.org/settings/api" info="Search, Discover, browsing rows and artwork." />
      <KeyConn s={s} id="mdblist" name="MDBList" env="MDBLIST_API_KEY" label="MDBList API key" url="https://mdblist.com/preferences/" info="IMDb, Rotten Tomatoes and Metacritic scores, for films and shows. Free key, 1,000 a day." />
      <ServerConn s={s} id="radarr" name="Radarr" prefix="RADARR" info="Downloads. The server asks Radarr; it never talks to download clients." />
    </LumenExpandList>
  );
}

function PicturesSettings() {
  const q = useSettings();
  const sc = useScrub();
  const qc = useQueryClient();
  const save = useSave('pictures');
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string>();
  const flip = async (k: string, v: boolean) => {
    setBusy(true);
    setErr(undefined);
    try {
      await save({ [k]: String(v) });
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  const s = q.data?.scrub;
  if (!s) return <p className="text-muted-foreground text-sm">Loading…</p>;
  const files = sc.data?.jobs.length ?? 0;
  return (
    <div className="flex flex-col gap-4">
      {!s.on && <NoteLine icon={InfoIcon} title="Scrub pictures are off." note="ffmpeg was not found, or SCRUB_ENABLED is false." />}
      <SettingField label="Pictures for streams" info="Real-Debrid and Easynews: one a minute first, then every 10 s. Library files always get them.">
        <Switch checked={s.streams} disabled={busy} onCheckedChange={(v) => flip('SCRUB_STREAMS', v)} />
      </SettingField>
      <SettingField label={`Every-${s.intervalS}-second set`} info="Made after the one-a-minute set, about 3.5 minutes a film.">
        <Switch checked={s.fine} disabled={busy} onCheckedChange={(v) => flip('SCRUB_FINE', v)} />
      </SettingField>
      {busy && <p className="text-muted-foreground text-xs">Saved. The server is restarting…</p>}
      {err && <p className="text-destructive text-xs">{err}</p>}
      <LumenExpandList>
        <LumenExpandRow id="cache" name="Cache" meta={`${files} ${files === 1 ? 'file' : 'files'} · ${bytes(sc.data?.bytes ?? 0)}`} icon={<SettingIcon icon={ImagesIcon} />} health="works">
          <div className="flex items-center justify-between gap-3 py-2 text-sm">
            <span className="text-muted-foreground">Pictures are kept for good, per exact file.</span>
            <LumenConfirm
              title="Clear the cache?"
              description="Every scrub picture is deleted. TVs make them again the next time they play each file."
              action="Clear cache"
              onConfirm={async () => {
                await api('/admin/scrub', { method: 'DELETE' });
                await qc.invalidateQueries({ queryKey: ['scrub'] });
              }}
            >
              <Button size="sm" variant="outline" disabled={!files}>Clear cache…</Button>
            </LumenConfirm>
          </div>
        </LumenExpandRow>
        <LumenExpandRow id="gpu" name="GPU" meta={gpuName(s.gpu)} icon={<SettingIcon icon={GaugeIcon} />} health={s.gpu === 'vaapi' ? 'works' : 'failed'}>
          <p className="py-2 text-muted-foreground text-sm">{s.gpu === 'vaapi' ? 'Pictures are decoded on the GPU.' : 'No GPU found: pictures are slower to make.'}</p>
        </LumenExpandRow>
      </LumenExpandList>
    </div>
  );
}

function TvsSettings() {
  const q = useTVs();
  const qc = useQueryClient();
  const tvs = q.data ?? [];
  if (!tvs.length) return <p className="text-muted-foreground text-sm">No TV has used this server yet.</p>;
  return (
    <LumenExpandList>
      {tvs.map((t) => (
        <LumenExpandRow
          key={t.name}
          id={t.name}
          name={t.name}
          meta={[t.app && `v${t.app}`, `seen ${ago(t.lastSeen)}`].filter(Boolean).join(' · ')}
          icon={<SettingIcon icon={TvIcon} />}
          health={t.live ? 'works' : null}
        >
          <div className="flex items-center justify-between gap-3 py-2 text-sm">
            <span className="text-muted-foreground">{t.live ? 'Connected for live updates.' : 'Not connected now.'}</span>
            <Button
              size="sm"
              variant="outline"
              onClick={async () => {
                await api(`/admin/tvs/${encodeURIComponent(t.name)}`, { method: 'DELETE' });
                await qc.invalidateQueries({ queryKey: ['tvs'] });
              }}
            >
              Forget this TV
            </Button>
          </div>
        </LumenExpandRow>
      ))}
    </LumenExpandList>
  );
}

/* ---------- Plugins ---------- */

type PluginEntry = {
  id: string;
  source: string;
  version: string;
  sha256: string;
  enabled: boolean;
  granted_hosts: string[];
  granted_secrets: string[];
  prev?: { version: string };
};
type PluginStatus = { id: string; kind: 'wasm' | 'http'; up: boolean; disabled?: boolean; error?: string; manifest?: { name: string; version: string; settings_page?: boolean } };
type PluginCheck = {
  staged: string;
  sha256: string;
  source: string;
  update_of?: string;
  new_hosts: string[];
  new_secrets: string[];
  warnings?: string[];
  manifest: { id: string; name: string; version: string; allowed_hosts?: string[]; secrets?: { id: string; label?: string }[] };
};
type PluginSecret = { id: string; label?: string; set: boolean; from: string; env: string };

const usePlugins = () => useQuery({ queryKey: ['plugins'], queryFn: () => api<{ installed: PluginEntry[]; plugins: PluginStatus[] }>('/admin/plugins') });

/** What a checked plugin asks for, shown before Install. */
function CheckSummary({ c }: { c: PluginCheck }) {
  const m = c.manifest;
  return (
    <FactList
      facts={[
        { label: 'Plugin', value: `${m.name} ${m.version}${c.update_of ? ` (now ${c.update_of})` : ''}` },
        { label: 'sha256', value: `${c.sha256.slice(0, 12)}…` },
        { label: 'Wants to reach', value: (m.allowed_hosts ?? []).join(', ') || 'nothing', wrap: true },
        { label: 'Reads secrets', value: (m.secrets ?? []).map((s) => s.id).join(', ') || 'none', wrap: true },
      ]}
    />
  );
}

/** Checks a source, shows what it asks for, installs on confirm. An update that asks for more needs a second confirm. */
function useInstall() {
  const qc = useQueryClient();
  const [check, setCheck] = useState<PluginCheck>();
  const [more, setMore] = useState(false);
  const moreRef = useRef(false); // set before the first dialog closes, so closing it does not drop the check
  const [err, setErr] = useState<string>();
  const run = async (f: () => Promise<PluginCheck>) => {
    setErr(undefined);
    try {
      setCheck(await f());
    } catch (e) {
      setErr((e as Error).message);
    }
  };
  const install = async (confirmNew: boolean) => {
    if (!check) return;
    const asksMore = check.update_of && (check.new_hosts.length || check.new_secrets.length);
    if (!confirmNew && (asksMore || check.warnings?.length)) {
      moreRef.current = true;
      setMore(true);
      return;
    }
    await api('/admin/plugins/install', json('POST', { staged: check.staged, source: check.source, confirm_new: confirmNew }, 60_000));
    moreRef.current = false;
    setCheck(undefined);
    setMore(false);
    await qc.invalidateQueries({ queryKey: ['plugins'] });
  };
  const dialogs = check && (
    <>
      <LumenConfirm
        open={!!check && !more}
        onOpenChange={(o) => !o && !moreRef.current && setCheck(undefined)}
        destructive={false}
        title={check.update_of ? `Update ${check.manifest.name}?` : `Install ${check.manifest.name}?`}
        description={<CheckSummary c={check} />}
        action={check.update_of ? 'Update' : 'Install'}
        onConfirm={() => install(false)}
        problem={(e) => (e as Error).message}
      />
      <LumenConfirm
        open={more}
        onOpenChange={(o) => {
          if (!o) {
            moreRef.current = false;
            setMore(false);
            setCheck(undefined);
          }
        }}
        destructive={false}
        title={check.update_of ? 'This update asks for more' : 'Check before installing'}
        description={[
          ...(check.warnings ?? []).map((w) => `Note: ${w}`),
          check.update_of && check.new_hosts.length && `New hosts: ${check.new_hosts.join(', ')}`,
          check.update_of && check.new_secrets.length && `New secrets: ${check.new_secrets.join(', ')}`,
        ]
          .filter(Boolean)
          .join('. ')}
        action={check.update_of ? 'Allow and update' : 'Install anyway'}
        onConfirm={() => install(true)}
        problem={(e) => (e as Error).message}
      />
    </>
  );
  return { run, dialogs, err };
}

function AddPlugin() {
  const [src, setSrc] = useState('');
  const { run, dialogs, err } = useInstall();
  return (
    <div className="flex flex-col gap-3">
      <SettingField label="From a URL or file path" info="A .wasm file: https://… (a release asset) or file:///… on the server.">
        <div className="flex gap-2">
          <Input value={src} placeholder="https://…/plugin.wasm" onChange={(e) => setSrc(e.target.value)} />
          <Button size="sm" variant="outline" disabled={!src.trim()} onClick={() => run(() => api<PluginCheck>('/admin/plugins/check', json('POST', { source: src.trim() }, 120_000)))}>
            Check
          </Button>
        </div>
      </SettingField>
      <SettingField label="Upload a file" info="A .wasm plugin from your computer.">
        <Input
          type="file"
          accept=".wasm,application/wasm"
          onChange={(e) => {
            const f = e.target.files?.[0];
            if (f) run(() => api<PluginCheck>('/admin/plugins/check', { method: 'POST', headers: { 'Content-Type': 'application/wasm' }, body: f, timeoutMs: 120_000 }));
            e.target.value = '';
          }}
        />
      </SettingField>
      {err && <p className="text-destructive text-xs">{err}</p>}
      {dialogs}
    </div>
  );
}

function PluginSecrets({ id }: { id: string }) {
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ['plugins', id, 'secrets'], queryFn: () => api<{ secrets: PluginSecret[] }>(`/admin/plugins/${id}/secrets`) });
  const [vals, setVals] = useState<Record<string, string>>({});
  const list = q.data?.secrets ?? [];
  if (!list.length) return null;
  return (
    <>
      {list.map((s) => (
        <SettingField key={s.id} label={s.label || s.id} info={`Or set ${s.env} in the container, which wins.`}>
          <div className="flex gap-2">
            <Input type="password" value={vals[s.id] ?? ''} placeholder={s.set ? `set (${s.from})` : 'not set'} onChange={(e) => setVals({ ...vals, [s.id]: e.target.value })} />
            <Button
              size="sm"
              variant="outline"
              disabled={!vals[s.id]}
              onClick={async () => {
                await api(`/admin/plugins/${id}/secrets/${s.id}`, json('PUT', { value: vals[s.id] }));
                setVals({ ...vals, [s.id]: '' });
                await qc.invalidateQueries({ queryKey: ['plugins', id, 'secrets'] });
              }}
            >
              Save
            </Button>
          </div>
        </SettingField>
      ))}
    </>
  );
}

function PluginRow({ e, st }: { e?: PluginEntry; st?: PluginStatus }) {
  const qc = useQueryClient();
  const { run, dialogs, err } = useInstall();
  const [problem, setProblem] = useState<string>();
  const id = (e?.id ?? st?.id) as string;
  const refresh = () => qc.invalidateQueries({ queryKey: ['plugins'] });
  const act = async (f: () => Promise<unknown>) => {
    setProblem(undefined);
    try {
      await f();
      await refresh();
    } catch (x) {
      setProblem((x as Error).message);
    }
  };
  const health = e && !e.enabled ? null : st?.up ? 'works' : 'failed';
  const version = e?.version ?? st?.manifest?.version;
  return (
    <LumenExpandRow
      id={id}
      name={st?.manifest?.name ?? id}
      meta={[version, e ? (e.enabled ? (st?.up ? 'up' : 'down') : 'off') : 'HTTP service'].filter(Boolean).join(' · ')}
      icon={<SettingIcon icon={PuzzleIcon} />}
      health={health}
      healthTitle={st?.error}
      toggle={e && { checked: e.enabled, label: 'On', onCheckedChange: (on) => act(() => api(`/admin/plugins/${id}/enabled`, json('PUT', { enabled: on }))) }}
    >
      <div className="flex flex-col gap-3 py-2 text-sm">
        {st?.manifest?.settings_page && (
          <a className="text-primary underline" href={`/plugins/${id}/settings/page`} target="_blank" rel="noreferrer">
            Settings
          </a>
        )}
        {e && <PluginSecrets id={id} />}
        {e && (
          <div className="flex flex-wrap gap-2">
            {e.source !== 'upload' && (
              <Button size="sm" variant="outline" onClick={() => run(() => api<PluginCheck>(`/admin/plugins/${id}/check`, { method: 'POST', timeoutMs: 120_000 }))}>
                Update
              </Button>
            )}
            {e.prev && (
              <LumenConfirm destructive={false} title={`Go back to ${e.prev.version}?`} action="Roll back" onConfirm={() => act(() => api(`/admin/plugins/${id}/rollback`, { method: 'POST', timeoutMs: 60_000 }))}>
                <Button size="sm" variant="outline">
                  Roll back to {e.prev.version}
                </Button>
              </LumenConfirm>
            )}
            <LumenConfirm
              title={`Remove ${id}?`}
              description="Its file is deleted. Its saved data is kept, so installing it again picks up where it left off."
              action="Remove"
              onConfirm={() => act(() => api(`/admin/plugins/${id}`, { method: 'DELETE' }))}
            >
              <Button size="sm" variant="outline">
                Remove…
              </Button>
            </LumenConfirm>
          </div>
        )}
        {!e && <p className="text-muted-foreground">Set in MARQUEE_PLUGINS as an HTTP service.</p>}
        {(err || problem) && <p className="text-destructive text-xs">{err || problem}</p>}
        {dialogs}
      </div>
    </LumenExpandRow>
  );
}

function PluginsSettings() {
  const q = usePlugins();
  if (q.isError) return <p className="text-destructive text-sm">{(q.error as Error).message}</p>;
  if (!q.data) return <p className="text-muted-foreground text-sm">Loading…</p>;
  const { installed, plugins } = q.data;
  const ids = [...new Set([...installed.map((e) => e.id), ...plugins.map((p) => p.id)])].sort();
  return (
    <div className="flex flex-col gap-4">
      {ids.length > 0 && (
        <LumenExpandList>
          {ids.map((id) => (
            <PluginRow key={id} e={installed.find((e) => e.id === id)} st={plugins.find((p) => p.id === id)} />
          ))}
        </LumenExpandList>
      )}
      <AddPlugin />
    </div>
  );
}

export const settingsGroups: SettingsGroupDef[] = [
  {
    label: 'Marquee Server',
    sections: [
      {
        id: 'integrations',
        title: 'Integrations',
        icon: KeyRoundIcon,
        description: 'The accounts and keys the server uses. They never go to the TVs. Saving one restarts the server, which takes a few seconds.',
        content: <Integrations />,
      },
      { id: 'pictures', title: 'Scrub pictures', icon: ImagesIcon, description: 'Thumbnails for seeking, made on the GPU.', content: <PicturesSettings /> },
      { id: 'tvs', title: 'TVs', icon: TvIcon, description: 'TVs that have connected to this server.', content: <TvsSettings /> },
      { id: 'plugins', title: 'Plugins', icon: PuzzleIcon, description: 'Content sources added to Marquee. Each runs sandboxed and reaches only the hosts it lists.', content: <PluginsSettings /> },
      {
        id: 'alerts',
        title: 'Alerts',
        icon: BellIcon,
        description: 'Tell me when a scrub job fails or a key stops working.',
        content: <p className="text-muted-foreground text-sm">Email or ntfy, set up once. Not built yet; failures show on the Overview and in the status bar meanwhile.</p>,
      },
    ],
  },
];

