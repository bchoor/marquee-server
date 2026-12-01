// marquee-server admin page: Search, Discover and Downloads first (owner request,
// 2026-11-28). Every answer comes from this server: person search and release
// ranking live there once, shared with the TV app; this page only draws them.
import {
  DetailsTable,
  DrawerSection,
  LumenDrawer,
  LumenLayout,
  LumenShell,
  NavGroup,
  NoteLine,
  useShell,
} from '@columenlabs/lumen-ui';
import { Badge } from '@columenlabs/lumen-ui/ui/badge';
import { Button } from '@columenlabs/lumen-ui/ui/button';
import { Input } from '@columenlabs/lumen-ui/ui/input';
import { Progress } from '@columenlabs/lumen-ui/ui/progress';
import { ToggleGroup, ToggleGroupItem } from '@columenlabs/lumen-ui/ui/toggle-group';
import { TooltipProvider } from '@columenlabs/lumen-ui/ui/tooltip';
import { QueryClient, QueryClientProvider, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Outlet,
  RouterProvider,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router';
import { CompassIcon, DownloadIcon, FilmIcon, GaugeIcon, ImagesIcon, InfoIcon, LayoutDashboardIcon, SearchIcon, TvIcon } from 'lucide-react';
import { StrictMode, useEffect, useState } from 'react';
import { createRoot } from 'react-dom/client';
import './app.css';

import { api } from './api';
import { Overview, Pictures, Tvs, settingsGroups, useNotes } from './admin';

const IMG = 'https://image.tmdb.org/t/p/w342';

type Title = {
  tmdb: number;
  type: 'movie' | 'series';
  name: string;
  year: string;
  poster: string;
  overview?: string;
  rating?: string;
  subtitle?: string;
  inLibrary?: boolean;
};

type PeopleAnswer = {
  strong: boolean;
  people: { id: number; name: string; department: string; rows: { kind: string; title: string; items: Title[] }[] }[];
};

type TmdbItem = {
  id: number;
  media_type?: string;
  title?: string;
  name?: string;
  release_date?: string;
  first_air_date?: string;
  poster_path?: string | null;
  overview?: string;
  vote_average?: number;
};

const fromTmdb = (x: TmdbItem, type?: 'movie' | 'series'): Title => ({
  tmdb: x.id,
  type: type ?? (x.media_type === 'tv' ? 'series' : 'movie'),
  name: x.title ?? x.name ?? '',
  year: (x.release_date ?? x.first_air_date ?? '').slice(0, 4),
  poster: x.poster_path ? IMG + x.poster_path : '',
  overview: x.overview,
  rating: x.vote_average ? x.vote_average.toFixed(1) : undefined,
});

type Release = {
  guid: string;
  indexerId: number;
  indexer: string;
  protocol: string;
  title: string;
  sizeLabel: string;
  res: number;
  picture: string;
  audio: string;
  kind: string;
  group: string;
  edition?: string;
  dts: boolean;
  best: boolean;
};

type QueueItem = {
  id: number;
  movieId: number;
  tmdb: number;
  title: string;
  year: number;
  release: string;
  pct: number;
  timeLeft: string;
  state: string;
  client: string;
  label: string;
  askedBy?: string;
};

/* ---------- posters ---------- */

function Poster({ t, onOpen, wide }: { t: Title; onOpen: (t: Title) => void; wide?: boolean }) {
  const sub = t.subtitle || [t.year, t.type === 'series' ? 'Show' : 'Movie'].filter(Boolean).join(' · ');
  return (
    <button
      type="button"
      onClick={() => onOpen(t)}
      className={`group flex shrink-0 flex-col gap-1.5 rounded-md text-left focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring ${wide ? 'w-full' : 'w-28'}`}
    >
      <div className="relative aspect-[2/3] w-full overflow-hidden rounded-md bg-muted ring-1 ring-border transition group-hover:ring-2 group-hover:ring-primary">
        {t.poster ? (
          <img src={t.poster} alt="" loading="lazy" className="size-full object-cover" />
        ) : (
          <span className="absolute inset-x-2 bottom-2 font-semibold text-xs leading-tight">{t.name}</span>
        )}
        {t.inLibrary && <Badge className="absolute top-1.5 right-1.5 h-5 px-1.5 text-[10px]">In library</Badge>}
      </div>
      <span className="truncate font-medium text-sm" title={t.name}>{t.name}</span>
      <div className="flex min-w-0 items-center justify-between gap-1 text-xs">
        <span className="truncate text-muted-foreground" title={sub}>{sub}</span>
        {t.rating && <span className="num text-muted-foreground">{t.rating}</span>}
      </div>
    </button>
  );
}

const Strip = ({ items, onOpen }: { items: Title[]; onOpen: (t: Title) => void }) => (
  <div className="flex gap-3 overflow-x-auto pb-1">
    {items.map((t) => <Poster key={`${t.type}-${t.tmdb}`} t={t} onOpen={onOpen} />)}
  </div>
);

const Grid = ({ items, onOpen }: { items: Title[]; onOpen: (t: Title) => void }) => (
  <div className="grid grid-cols-[repeat(auto-fill,minmax(7rem,1fr))] gap-4">
    {items.map((t) => <Poster key={`${t.type}-${t.tmdb}`} t={t} onOpen={onOpen} wide />)}
  </div>
);

/* ---------- release filter: the TV's Download filter (Type, Resolution, Picture, Sound) ---------- */

// option lists, not objects: "2160" as an object key would sort ahead of "any"
const FILTERS = {
  type: { label: 'Type', options: [['any', 'Any'], ['usenet', 'Usenet'], ['torrent', 'Torrent']] },
  res: { label: 'Resolution', options: [['any', 'Any'], ['2160', '4K'], ['1080', '1080p'], ['720', '720p']] },
  pic: { label: 'Picture', options: [['any', 'Any'], ['dv', 'DV'], ['hdr', 'HDR'], ['sdr', 'SDR']] },
  snd: { label: 'Sound', options: [['any', 'Any'], ['atmos', 'Atmos'], ['nodts', 'No DTS']] },
} as const;
type FilterKey = keyof typeof FILTERS;
type Filter = Record<FilterKey, string>;
const ANY: Filter = { type: 'any', res: 'any', pic: 'any', snd: 'any' };

function matches(r: Release, f: Filter): boolean {
  const type = f.type === 'any' || r.protocol.toLowerCase() === f.type;
  const res =
    f.res === 'any' ||
    (f.res === '2160' ? r.res >= 2160 : f.res === '1080' ? r.res >= 1080 && r.res < 2160 : r.res >= 720 && r.res < 1080);
  const pic =
    f.pic === 'any' ||
    (f.pic === 'dv' ? r.picture === 'DV' : f.pic === 'hdr' ? r.picture.startsWith('HDR') : r.picture === 'SDR' || !r.picture);
  const snd = f.snd === 'any' || (f.snd === 'atmos' ? /atmos/i.test(r.audio) : !r.dts);
  return type && res && pic && snd;
}

function ReleaseFilter({ value, onChange }: { value: Filter; onChange: (f: Filter) => void }) {
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-2 pb-2">
      {(Object.keys(FILTERS) as FilterKey[]).map((k) => (
        <div key={k} className="flex items-center gap-1.5">
          <span className="text-muted-foreground text-xs uppercase tracking-wide">{FILTERS[k].label}</span>
          <ToggleGroup type="single" variant="outline" size="sm" value={value[k]} onValueChange={(v) => v && onChange({ ...value, [k]: v })}>
            {FILTERS[k].options.map(([v, label]) => (
              <ToggleGroupItem key={v} value={v}>{label}</ToggleGroupItem>
            ))}
          </ToggleGroup>
        </div>
      ))}
    </div>
  );
}

/* ---------- title drawer: releases and Download ---------- */

function TitleDrawer({ t, onClose }: { t: Title | null; onClose: () => void }) {
  const isMovie = t?.type === 'movie';
  const qc = useQueryClient();
  const rel = useQuery({
    queryKey: ['releases', t?.tmdb],
    enabled: !!t && isMovie,
    staleTime: 5 * 60_000,
    queryFn: () =>
      api<{ movieId: number; hasFile: boolean; releases: Release[] }>(`/radarr/releases?tmdb=${t?.tmdb}`, { timeoutMs: 160_000 }),
  });
  const [pick, setPick] = useState<string>();
  const [filter, setFilter] = useState<Filter>(ANY);
  useEffect(() => setFilter(ANY), [t?.tmdb]);
  useEffect(() => setPick(rel.data?.releases.find((r) => r.best)?.guid ?? rel.data?.releases[0]?.guid), [rel.data]);
  const grab = useMutation({
    mutationFn: (r: Release) =>
      api('/radarr/grab', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ movieId: rel.data?.movieId, guid: r.guid, indexerId: r.indexerId }),
        timeoutMs: 60_000,
      }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['queue'] }),
  });
  useEffect(() => grab.reset(), [t?.tmdb]); // eslint-disable-line react-hooks/exhaustive-deps -- reset per title opened
  const all = rel.data?.releases ?? [];
  const list = all.filter((r) => matches(r, filter));
  const filtered = list.length !== all.length;
  const chosen = list.find((r) => r.guid === pick);
  // the filter hid the picked release: the best one it shows is picked instead, as on the TV
  const fallback = list.find((r) => r.best)?.guid ?? list[0]?.guid;
  useEffect(() => {
    if (!chosen && fallback) setPick(fallback);
  }, [chosen, fallback]);
  if (!t) return null;
  const have = t.inLibrary || rel.data?.hasFile;
  const dts = list.filter((r) => r.dts).length;

  let footer = null;
  if (isMovie && !have) {
    footer = (
      <Button size="sm" disabled={!chosen || grab.isPending || grab.isSuccess} onClick={() => chosen && grab.mutate(chosen)}>
        <DownloadIcon />
        {grab.isSuccess ? 'Sent to Radarr' : grab.isPending ? 'Sending…' : chosen ? `Download ${chosen.sizeLabel}` : 'Download'}
      </Button>
    );
  }

  return (
    <LumenDrawer
      open={!!t}
      onClose={onClose}
      dock="title"
      defaultSize="46%"
      title={t.name}
      description={[t.year, t.type === 'series' ? 'Show' : 'Movie', t.rating && `TMDB ${t.rating}`].filter(Boolean).join(' · ')}
      footerStart={
        have
          ? 'In your library'
          : rel.isSuccess
            ? filtered
              ? `${list.length} of ${all.length} releases`
              : `${list.length - dts} releases${dts ? ` · ${dts} DTS at the end` : ''}`
            : undefined
      }
      footer={footer}
    >
      <div className="flex gap-4">
        {t.poster && <img src={t.poster} alt="" className="aspect-[2/3] w-24 shrink-0 rounded-md object-cover ring-1 ring-border" />}
        <p className="min-w-0 text-muted-foreground text-sm leading-relaxed">{t.overview || 'No description.'}</p>
      </div>
      {!isMovie && <NoteLine icon={InfoIcon} title="Shows can't download yet." note="That needs Sonarr. Movies go through Radarr." />}
      {grab.isError && <NoteLine icon={InfoIcon} title="Not sent." note={(grab.error as Error).message} />}
      {grab.isSuccess && <NoteLine icon={DownloadIcon} title="Sent to Radarr." note="It shows under Downloads." />}
      {isMovie && !have && (
        <DrawerSection
          icon={DownloadIcon}
          title="Releases"
          count={rel.isSuccess ? list.length : null}
          defaultOpen
          hint="Best first: resolution, then DV/HDR, then Atmos/TrueHD, then bigger. DTS last."
        >
          {rel.isPending && <p className="py-3 text-muted-foreground text-sm">Asking every indexer. This can take up to a minute…</p>}
          {rel.isError && <p className="py-3 text-destructive text-sm">{(rel.error as Error).message}</p>}
          {all.length > 0 && <ReleaseFilter value={filter} onChange={setFilter} />}
          {rel.isSuccess && all.length === 0 && <p className="py-3 text-muted-foreground text-sm">No releases found.</p>}
          {all.length > 0 && list.length === 0 && <p className="py-3 text-muted-foreground text-sm">No releases match this filter.</p>}
          {list.length > 0 && (
            <DetailsTable
              head={[
                { label: 'Release', grow: true },
                { label: 'Audio', hideOnPhone: true },
                { label: 'Group', hideOnPhone: true },
                { label: 'Size', right: true },
              ]}
              selected={pick}
              onSelect={setPick}
              rows={list.map((x) => ({
                key: x.guid,
                cells: [
                  <span key="n" className={`flex min-w-0 items-center gap-1.5 ${x.dts ? 'opacity-50' : ''}`} title={x.title}>
                    {x.best && <Badge className="h-5 px-1.5 text-[10px]">Best</Badge>}
                    <span className="truncate">
                      {[x.res ? `${x.res}p` : '', x.picture, x.kind, x.edition].filter(Boolean).join(' ')}
                      {/* Audio and group columns hide on a phone, so name them here. */}
                      <span className={`sm:hidden ${x.dts ? 'text-destructive' : 'text-muted-foreground'}`}>
                        {[x.audio, x.group].filter(Boolean).map((v) => ` · ${v}`).join('')}
                      </span>
                    </span>
                  </span>,
                  <span key="a" className={x.dts ? 'text-destructive' : ''} title={x.dts ? "The soundbar can't play DTS" : undefined}>
                    {x.audio || '–'}
                  </span>,
                  x.group || x.indexer,
                  <span key="s" className="num">{x.sizeLabel}</span>,
                ],
              }))}
            />
          )}
        </DrawerSection>
      )}
    </LumenDrawer>
  );
}

function useTitle() {
  const [open, setOpen] = useState<Title | null>(null);
  return { open, setOpen };
}

/* ---------- Search ---------- */

function useDebounced(v: string, ms = 350) {
  const [d, setD] = useState(v);
  useEffect(() => {
    const t = setTimeout(() => setD(v), ms);
    return () => clearTimeout(t);
  }, [v, ms]);
  return d;
}

function Search() {
  const { open, setOpen } = useTitle();
  const [q, setQ] = useState('');
  const term = useDebounced(q.trim());
  const people = useQuery({
    queryKey: ['people', term],
    enabled: term.length >= 2,
    queryFn: () => api<PeopleAnswer>(`/search/people?q=${encodeURIComponent(term)}`),
  });
  const titles = useQuery({
    queryKey: ['multi', term],
    enabled: term.length >= 2,
    queryFn: () =>
      api<{ results: TmdbItem[] }>(`/tmdb/3/search/multi?query=${encodeURIComponent(term)}&include_adult=false`).then((r) =>
        r.results.filter((x) => x.media_type === 'movie' || x.media_type === 'tv').map((x) => fromTmdb(x)),
      ),
  });
  const person = people.data?.people[0];
  const personCards = person
    ? person.rows.filter((r) => r.items.length).map((r) => ({
        id: `p-${r.kind}`,
        title: `${r.title} · ${r.items.length}`,
        children: <Strip items={r.items} onOpen={setOpen} />,
      }))
    : [];
  const titleCard = titles.data?.length
    ? [{ id: 'titles', title: `Titles · ${titles.data.length}`, children: <Grid items={titles.data} onOpen={setOpen} /> }]
    : [];
  const cards = people.data?.strong ? [...personCards, ...titleCard] : [...titleCard, ...personCards];
  const busy = term.length >= 2 && (people.isFetching || titles.isFetching);
  return (
    <>
      <LumenLayout
        crumbs={[{ label: 'Search' }]}
        meta="Same search as the TVs"
        cards={[
          {
            id: 'box',
            title: 'Search',
            icon: SearchIcon,
            children: (
              <div className="flex flex-col gap-2">
                <div className="relative">
                  <SearchIcon className="-translate-y-1/2 absolute top-1/2 left-3 size-4 text-muted-foreground" />
                  <Input
                    id="q"
                    autoFocus
                    value={q}
                    onChange={(e) => setQ(e.target.value)}
                    className="h-11 pl-9 text-base"
                    placeholder="A movie, a show or a person"
                  />
                </div>
                <p className="text-muted-foreground text-xs">
                  {busy
                    ? 'Searching…'
                    : person
                      ? `${person.name} · ${person.department === 'Directing' ? 'director' : 'actor'} · ${personCards.length} ${personCards.length === 1 ? 'row' : 'rows'}, newest first.${people.data?.strong && titleCard.length ? ` Titles named "${term}" are below.` : ''}`
                      : term.length >= 2 && titles.isSuccess && !titles.data?.length
                        ? 'Nothing found.'
                        : 'Type a title or a name. A name shows what they were in.'}
                </p>
              </div>
            ),
          },
          ...cards,
        ]}
      />
      <TitleDrawer t={open} onClose={() => setOpen(null)} />
    </>
  );
}

/* ---------- Discover ---------- */

const GENRES: Record<string, { movie: number; tv: number }> = {
  'Sci-fi': { movie: 878, tv: 10765 },
  Action: { movie: 28, tv: 10759 },
  Thriller: { movie: 53, tv: 9648 },
  Drama: { movie: 18, tv: 18 },
  Comedy: { movie: 35, tv: 35 },
  Horror: { movie: 27, tv: 9648 },
  Animation: { movie: 16, tv: 16 },
};

function Discover() {
  const { open, setOpen } = useTitle();
  const [type, setType] = useState<'movie' | 'tv'>('movie');
  const [sort, setSort] = useState('trending');
  const [genre, setGenre] = useState<string | null>(null);
  const path =
    sort === 'trending' && !genre
      ? `/tmdb/3/trending/${type}/week`
      : `/tmdb/3/discover/${type}?${new URLSearchParams({
          sort_by: sort === 'rated' ? 'vote_average.desc' : sort === 'new' ? (type === 'movie' ? 'primary_release_date.desc' : 'first_air_date.desc') : 'popularity.desc',
          'vote_count.gte': sort === 'rated' ? '500' : sort === 'new' ? '50' : '0',
          ...(sort === 'new' ? { [type === 'movie' ? 'primary_release_date.lte' : 'first_air_date.lte']: new Date().toISOString().slice(0, 10) } : {}),
          ...(genre ? { with_genres: String(GENRES[genre][type]) } : {}),
        })}`;
  const list = useQuery({
    queryKey: ['discover', path],
    queryFn: () =>
      api<{ results: TmdbItem[]; total_results?: number }>(path).then((r) => ({
        items: r.results.map((x) => fromTmdb(x, type === 'tv' ? 'series' : 'movie')),
        total: r.total_results ?? r.results.length,
      })),
  });
  return (
    <>
      <LumenLayout
        crumbs={[{ label: 'Discover' }]}
        meta={list.data ? `From TMDB · ${list.data.items.length} of ${list.data.total.toLocaleString()}` : 'From TMDB'}
        cards={[
          {
            id: 'filters',
            title: 'Filters',
            icon: CompassIcon,
            children: (
              <div className="flex flex-wrap items-center gap-3">
                <ToggleGroup type="single" variant="outline" size="sm" value={type} onValueChange={(v) => v && setType(v as 'movie' | 'tv')}>
                  <ToggleGroupItem value="movie">Movies</ToggleGroupItem>
                  <ToggleGroupItem value="tv">Shows</ToggleGroupItem>
                </ToggleGroup>
                <ToggleGroup type="single" variant="outline" size="sm" value={sort} onValueChange={(v) => v && setSort(v)}>
                  <ToggleGroupItem value="trending">Trending</ToggleGroupItem>
                  <ToggleGroupItem value="popular">Popular</ToggleGroupItem>
                  <ToggleGroupItem value="new">Newest</ToggleGroupItem>
                  <ToggleGroupItem value="rated">Top rated</ToggleGroupItem>
                </ToggleGroup>
                <div className="flex flex-wrap gap-1.5">
                  {Object.keys(GENRES).map((g) => (
                    <button type="button" key={g} onClick={() => setGenre(genre === g ? null : g)}>
                      <Badge variant={genre === g ? 'default' : 'outline'} className="cursor-pointer">{g}</Badge>
                    </button>
                  ))}
                </div>
              </div>
            ),
          },
          {
            id: 'grid',
            title: [genre, sort === 'trending' && !genre ? 'Trending this week' : sort === 'rated' ? 'Top rated' : sort === 'new' ? 'Newest' : 'Popular'].filter(Boolean).join(' · '),
            children: list.isError ? (
              <p className="text-destructive text-sm">{(list.error as Error).message}</p>
            ) : list.isPending ? (
              <p className="text-muted-foreground text-sm">Loading…</p>
            ) : (
              <Grid items={list.data.items} onOpen={setOpen} />
            ),
          },
        ]}
      />
      <TitleDrawer t={open} onClose={() => setOpen(null)} />
    </>
  );
}

/* ---------- Downloads ---------- */

const stateLabel: Record<string, string> = { queued: 'Queued', importing: 'Ready', warning: 'Stalled', downloading: '' };

function left(t: string) {
  if (!t) return '–';
  const days = t.includes('.') && t.indexOf('.') < t.indexOf(':') ? Number(t.split('.')[0]) : 0;
  const [h, m] = t.replace(/^\d+\./, '').split(':').map(Number);
  if (days) return `${days} d ${h} h`;
  if (h) return `${h} h ${m} min`;
  return `${Math.max(1, m || 0)} min`;
}

function useQueue() {
  return useQuery({
    queryKey: ['queue'],
    queryFn: () => api<{ queue: QueueItem[] }>('/radarr/queue').then((r) => r.queue),
    refetchOnWindowFocus: true,
  });
}

/** The server's event stream: it says when the download queue changed, so nothing here polls. */
function useEvents() {
  const qc = useQueryClient();
  useEffect(() => {
    const es = new EventSource('/events');
    es.addEventListener('radarr.queue', () => qc.invalidateQueries({ queryKey: ['queue'] }));
    es.addEventListener('trakt.rows', () => qc.invalidateQueries({ queryKey: ['overview'] }));
    es.onopen = () => qc.invalidateQueries({ queryKey: ['queue'] }); // also after a server restart
    return () => es.close();
  }, [qc]);
}

function Downloads() {
  const q = useQueue();
  return (
    <LumenLayout
      crumbs={[{ label: 'Downloads' }]}
      meta="Live from Radarr"
      cards={[
        {
          id: 'dl',
          title: 'Downloads',
          icon: DownloadIcon,
          kind: 'table',
          children: q.isError ? (
            <p className="p-4 text-destructive text-sm">{(q.error as Error).message}</p>
          ) : q.data && q.data.length === 0 ? (
            <p className="p-4 text-muted-foreground text-sm">Nothing downloading. Find a film under Search or Discover.</p>
          ) : (
            <DetailsTable
              head={[
                { label: 'Title', grow: true },
                { label: 'Release', hideOnPhone: true },
                { label: 'Progress' },
                { label: 'Left', right: true },
                { label: 'Asked from', hideOnPhone: true },
              ]}
              rows={(q.data ?? []).map((d) => ({
                key: String(d.id),
                cells: [
                  <span key="t" className="truncate" title={d.release}>{d.year ? `${d.title} (${d.year})` : d.title}</span>,
                  <span key="r" className="truncate" title={d.release}>{d.label || '–'}</span>,
                  <div key="p" className="flex w-28 items-center gap-2 sm:w-36">
                    <Progress value={d.pct} className="h-1.5 flex-1" />
                    <span className="w-12 truncate text-muted-foreground text-xs sm:w-16">{stateLabel[d.state] || `${d.pct}%`}</span>
                  </div>,
                  <span key="l" className="num">{d.state === 'downloading' ? left(d.timeLeft) : '–'}</span>,
                  d.askedBy || '–',
                ],
              }))}
            />
          ),
        },
      ]}
    />
  );
}

/* ---------- Usage ---------- */

type Counts = { upstream: number; cached: number; refused: number; failed: number };
type ServiceUsage = {
  name: string;
  limit: { daily?: number; note: string };
  today: Counts;
  yesterday: Counts;
  clients: (Counts & { name: string })[] | null;
  refusingUntil?: string;
};

const n = (v: number) => v.toLocaleString();

function Usage() {
  const q = useQuery({
    queryKey: ['usage'],
    queryFn: () => api<{ day: string; services: ServiceUsage[] }>('/usage'),
    refetchOnWindowFocus: true,
  });
  const services = q.data?.services ?? [];
  return (
    <LumenLayout
      crumbs={[{ label: 'Usage' }]}
      meta={q.data ? `Third-party calls the server made today (${q.data.day}, UTC)` : 'Third-party calls'}
      cards={[
        ...(q.isError ? [{ id: 'err', title: 'Usage', icon: GaugeIcon, children: <p className="p-4 text-destructive text-sm">{(q.error as Error).message}</p> }] : []),
        ...services.map((s) => ({
          id: s.name,
          title: s.name,
          icon: GaugeIcon,
          children: (
            <div className="min-w-0 space-y-3">
              {s.limit.daily ? (
                <div className="space-y-1">
                  <div className="flex justify-between text-sm">
                    <span>Today</span>
                    <span className="num">{n(s.today.upstream)} of {n(s.limit.daily)}</span>
                  </div>
                  <Progress value={Math.min(100, (100 * s.today.upstream) / s.limit.daily)} className="h-1.5" />
                </div>
              ) : null}
              <p className="text-muted-foreground text-xs">{s.limit.note}</p>
              {s.refusingUntil && (
                <p className="text-destructive text-sm">Refusing calls until {new Date(s.refusingUntil).toLocaleTimeString()}. The cache answers meanwhile.</p>
              )}
              <DetailsTable
                head={[
                  { label: 'Client', grow: true },
                  { label: 'Calls', right: true },
                  { label: 'Cache', right: true, hideOnPhone: true },
                  { label: 'Refused', right: true },
                  { label: 'Failed', right: true, hideOnPhone: true },
                ]}
                rows={[
                  ...(s.clients ?? []).map((c) => ({
                    key: c.name,
                    cells: [c.name, <span key="u" className="num">{n(c.upstream)}</span>, <span key="c" className="num">{n(c.cached)}</span>, <span key="r" className="num">{n(c.refused)}</span>, <span key="f" className="num">{n(c.failed)}</span>],
                  })),
                  {
                    key: '__y',
                    cells: [<span key="y" className="text-muted-foreground">Yesterday, all clients</span>, <span key="u" className="num">{n(s.yesterday.upstream)}</span>, <span key="c" className="num">{n(s.yesterday.cached)}</span>, <span key="r" className="num">{n(s.yesterday.refused)}</span>, <span key="f" className="num">{n(s.yesterday.failed)}</span>],
                  },
                ]}
              />
            </div>
          ),
        })),
      ]}
    />
  );
}

/* ---------- frame ---------- */

function Frame() {
  useEvents();
  const q = useQueue();
  const notes = useNotes();
  const active = q.data?.filter((d) => d.state !== 'importing').length ?? 0;
  return (
    <LumenShell
      app="marquee-server"
      appLabel="Marquee Server"
      brand={<span className="flex items-center gap-2 px-2 font-semibold"><FilmIcon className="size-4" />Marquee Server</span>}
      nav={
        <NavGroup
          items={[
            { title: 'Search', to: '/', icon: SearchIcon, exact: true },
            { title: 'Discover', to: '/ui/discover', icon: CompassIcon },
            { title: 'Downloads', to: '/ui/downloads', icon: DownloadIcon, badge: active || undefined },
            { title: 'Overview', to: '/ui/overview', icon: LayoutDashboardIcon },
            { title: 'Scrub pictures', to: '/ui/pictures', icon: ImagesIcon },
            { title: 'TVs', to: '/ui/tvs', icon: TvIcon },
            { title: 'Usage', to: '/ui/usage', icon: GaugeIcon },
          ]}
        />
      }
      user={{ email: 'household', name: 'Household' }}
      settingsGroups={settingsGroups}
      bar={{
        sync: q.data?.length ? { state: 'syncing', label: 'Downloads', done: q.data.filter((d) => d.state === 'importing').length, total: q.data.length } : null,
        messages: notes.map((n) => ({ text: `${n.title.replace(/\.$/, '')} · ${n.note.replace(/\.$/, '')}`, tone: 'warning' as const })),
      }}
    >
      <OpenSettingsOnStart />
      <Outlet />
    </LumenShell>
  );
}

/** #server-settings (or #settings-<section>) opens Settings when the page loads. */
function OpenSettingsOnStart() {
  const { openSettings } = useShell();
  useEffect(() => {
    const m = location.hash.match(/^#(?:server-)?settings(?:-(\w+))?$/);
    if (m) setTimeout(() => openSettings(m[1] ?? 'integrations'), 300);
  }, [openSettings]);
  return null;
}

const root = createRootRoute({ component: Frame });
const routeTree = root.addChildren([
  createRoute({ getParentRoute: () => root, path: '/', component: Search }),
  createRoute({ getParentRoute: () => root, path: '/ui/discover', component: Discover }),
  createRoute({ getParentRoute: () => root, path: '/ui/downloads', component: Downloads }),
  createRoute({ getParentRoute: () => root, path: '/ui/usage', component: Usage }),
  createRoute({ getParentRoute: () => root, path: '/ui/overview', component: Overview }),
  createRoute({ getParentRoute: () => root, path: '/ui/pictures', component: Pictures }),
  createRoute({ getParentRoute: () => root, path: '/ui/tvs', component: Tvs }),
]);
const router = createRouter({ routeTree });
const queryClient = new QueryClient({ defaultOptions: { queries: { retry: 1, refetchOnWindowFocus: false } } });

createRoot(document.getElementById('root') as HTMLElement).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <RouterProvider router={router} />
      </TooltipProvider>
    </QueryClientProvider>
  </StrictMode>,
);
