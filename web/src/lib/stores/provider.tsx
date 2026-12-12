import { useCallback, useMemo, useRef, useState, type ReactNode } from "react";
import { ApiError, api, type ImagesResponse } from "../api";
import type { DaemonStatus, Desktop, ImageMeta, ImageStatus, Me, Snapshot, Volume } from "../types";
import { StoreCtx } from "./context";
import { usePolling } from "./use-polling";
import type { Event, Sample } from "./types";

const MAX_SAMPLES = 48;

/**
 * Call `set(value)` only when the payload differs from the last one applied
 * for `key`. Polls usually return byte-identical JSON; skipping the setter
 * keeps the previous reference, so consumers don't re-render on no-ops.
 */
function setIfChanged<T>(
  cache: Map<string, string>,
  key: string,
  value: T,
  set: (v: T) => void,
) {
  const serialized = JSON.stringify(value) ?? "undefined";
  if (cache.get(key) === serialized) return;
  cache.set(key, serialized);
  set(value);
}

export function StoreProvider({ children }: { children: ReactNode }) {
  const [status, setStatus] = useState<DaemonStatus>();
  const [desktops, setDesktops] = useState<Desktop[]>([]);
  const [volumes, setVolumes] = useState<Volume[]>([]);
  const [snapshots, setSnapshots] = useState<Snapshot[]>([]);
  const [images, setImages] = useState<string[]>([]);
  const [imageMeta, setImageMeta] = useState<Record<string, ImageMeta>>({});
  const [catalogue, setCatalogue] = useState<ImageStatus[]>([]);
  const [history, setHistory] = useState<Sample[]>([]);
  const [events, setEvents] = useState<Event[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string>();
  const [unauthorized, setUnauthorized] = useState(false);
  const [me, setMe] = useState<Me | null>(null);
  const [needsSetup, setNeedsSetup] = useState(false);
  const busy = useRef(false);
  const lastDesktops = useRef<Map<string, string>>(new Map());
  // Serialized payload last applied per slice, for setIfChanged.
  const payloadCache = useRef<Map<string, string>>(new Map());
  // True once setupStatus/me have established an identity. While true, polls
  // skip both endpoints (7 req/tick → 4); any 401 flips it back off so the
  // next poll re-checks identity (login screen / expired session / logout,
  // which surfaces as a 401 from status()).
  const identityReady = useRef(false);
  const imagesBusy = useRef(false);
  const imagesCount = useRef(0);
  const lastSampleCounts = useRef("");
  const historyLen = useRef(0);

  const refreshImages = useCallback(async () => {
    if (imagesBusy.current) return;
    imagesBusy.current = true;
    try {
      const im = await api.images();
      setIfChanged(payloadCache.current, "images", im.images ?? [], setImages);
      setIfChanged(payloadCache.current, "imageMeta", im.image_meta ?? {}, setImageMeta);
      setIfChanged(payloadCache.current, "catalogue", im.catalogue ?? [], setCatalogue);
      imagesCount.current = im.images?.length ?? 0;
    } catch (e) {
      if (e instanceof ApiError && e.status === 401) {
        identityReady.current = false;
        payloadCache.current.delete("me");
        setMe(null);
        setUnauthorized(true);
      }
      // Other failures keep the last known lists rather than blanking them.
    } finally {
      imagesBusy.current = false;
    }
  }, []);

  const refresh = useCallback(async () => {
    if (busy.current) return;
    busy.current = true;
    try {
      // Identity first, but only until it is established: setup status is
      // public, everything else needs it. Once known, later polls go straight
      // to the data slices; a 401 anywhere re-arms this check.
      let fetchImages = false;
      if (!identityReady.current) {
        const setup = await api.auth.setupStatus().catch(() => undefined);
        if (setup?.needs_setup) {
          setNeedsSetup(true);
          payloadCache.current.delete("me");
          setMe(null);
          setUnauthorized(false);
          setLoading(false);
          return;
        }
        setNeedsSetup(false);
        const identity = await api.auth.me().catch((e) => {
          if (e instanceof ApiError && e.status === 401) throw e;
          return undefined;
        });
        if (!identity) {
          setError("connection failed");
          return;
        }
        setIfChanged(payloadCache.current, "me", identity, setMe);
        identityReady.current = true;
        // Images change rarely and only on demand (pulls, host-side builds),
        // so they ride along once here and are otherwise fetched via
        // refreshImages by the pages/dialogs that need them.
        fetchImages = true;
      }
      const [st, d, v, s, im] = await Promise.all([
        api.status().catch((e) => {
          if (e instanceof ApiError && e.status === 401) throw e;
          return undefined;
        }),
        api.desktops.list().catch(() => ({ desktops: [] })),
        api.volumes.list().catch(() => ({ volumes: [] })),
        api.snapshots.list().catch(() => ({ snapshots: [] })),
        fetchImages
          ? api.images().catch((): ImagesResponse => ({ images: [] }))
          : Promise.resolve(undefined),
      ]);
      const ds = d.desktops ?? [];
      setIfChanged(payloadCache.current, "status", st, setStatus);
      setIfChanged(payloadCache.current, "desktops", ds, setDesktops);
      setIfChanged(payloadCache.current, "volumes", v.volumes ?? [], setVolumes);
      setIfChanged(payloadCache.current, "snapshots", s.snapshots ?? [], setSnapshots);
      if (im) {
        setIfChanged(payloadCache.current, "images", im.images ?? [], setImages);
        setIfChanged(payloadCache.current, "imageMeta", im.image_meta ?? {}, setImageMeta);
        setIfChanged(payloadCache.current, "catalogue", im.catalogue ?? [], setCatalogue);
        imagesCount.current = im.images?.length ?? 0;
      }
      setError(undefined);
      setUnauthorized(false);

      // Derive an event log from desktop state transitions between polls.
      const prev = lastDesktops.current;
      const now = new Map(ds.map((x) => [x.id, x.state]));
      const fresh: Event[] = [];
      const t = Date.now();
      for (const x of ds) {
        const before = prev.get(x.id);
        if (before === undefined) {
          fresh.push({ t, kind: "created", message: `${x.id} appeared (${x.state})` });
        } else if (before !== x.state) {
          fresh.push({ t, kind: "state", message: `${x.id} ${before} → ${x.state}` });
        }
      }
      for (const [id] of prev) {
        if (!now.has(id)) fresh.push({ t, kind: "gone", message: `${id} destroyed` });
      }
      lastDesktops.current = now;
      if (fresh.length) setEvents((e) => [...fresh.reverse(), ...e].slice(0, 200));

      const sample: Sample = {
        t: Date.now(),
        ready: ds.filter((x) => x.state === "ready").length,
        paused: ds.filter((x) => x.state === "paused").length,
        booting: ds.filter((x) => x.state === "booting").length,
        desktops: ds.length,
        idle: st?.pool.idle ?? 0,
        volumes: v.volumes?.length ?? 0,
        snapshots: s.snapshots?.length ?? 0,
        images: imagesCount.current,
      };
      // Only append when the counts actually moved; an identical sample would
      // churn history (and every chart consumer) for no visible change. The
      // first few samples always append so the charts get their seed line
      // during the fast burst on first paint.
      const countsKey = JSON.stringify({
        ready: sample.ready,
        paused: sample.paused,
        booting: sample.booting,
        desktops: sample.desktops,
        idle: sample.idle,
        volumes: sample.volumes,
        snapshots: sample.snapshots,
        images: sample.images,
      });
      if (countsKey !== lastSampleCounts.current || historyLen.current < 8) {
        lastSampleCounts.current = countsKey;
        historyLen.current += 1;
        setHistory((h) => [...h, sample].slice(-MAX_SAMPLES));
      }
    } catch (e) {
      if (e instanceof ApiError && e.status === 401) {
        identityReady.current = false;
        payloadCache.current.delete("me");
        setMe(null);
        setUnauthorized(true);
      } else {
        setError(e instanceof Error ? e.message : "connection failed");
      }
    } finally {
      busy.current = false;
      setLoading(false);
    }
  }, []);

  usePolling(refresh);

  const value = useMemo(
    () => ({
      status,
      desktops,
      volumes,
      snapshots,
      images,
      imageMeta,
      catalogue,
      history,
      events,
      loading,
      error,
      unauthorized,
      me,
      needsSetup,
      refresh,
      refreshImages,
    }),
    [
      status,
      desktops,
      volumes,
      snapshots,
      images,
      imageMeta,
      catalogue,
      history,
      events,
      loading,
      error,
      unauthorized,
      me,
      needsSetup,
      refresh,
      refreshImages,
    ],
  );

  return <StoreCtx.Provider value={value}>{children}</StoreCtx.Provider>;
}
