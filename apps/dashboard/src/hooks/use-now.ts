import { useCallback, useRef, useSyncExternalStore } from "react";

type ClockBucket = {
  now: number;
  listeners: Set<() => void>;
  timer: number | undefined;
  onVisibilityChange: (() => void) | undefined;
};

const buckets = new Map<number, ClockBucket>();

function getBucket(interval: number): ClockBucket {
  let bucket = buckets.get(interval);
  if (bucket === undefined) {
    bucket = {
      now: Date.now(),
      listeners: new Set(),
      timer: undefined,
      onVisibilityChange: undefined,
    };
    buckets.set(interval, bucket);
  }
  return bucket;
}

function subscribeToInterval(interval: number, listener: () => void): () => void {
  const bucket = getBucket(interval);
  bucket.listeners.add(listener);

  if (bucket.timer === undefined) {
    const tick = () => {
      bucket.now = Math.max(bucket.now, Date.now());
      for (const notify of bucket.listeners) notify();
    };
    const current = Date.now();
    if (current > bucket.now) {
      bucket.now = current;
    }
    bucket.timer = window.setInterval(tick, interval);
    bucket.onVisibilityChange = () => {
      if (document.visibilityState === "visible") tick();
    };
    document.addEventListener("visibilitychange", bucket.onVisibilityChange);
  }

  return () => {
    bucket.listeners.delete(listener);
    if (bucket.listeners.size === 0) {
      if (bucket.timer !== undefined) window.clearInterval(bucket.timer);
      if (bucket.onVisibilityChange !== undefined) {
        document.removeEventListener("visibilitychange", bucket.onVisibilityChange);
      }
      buckets.delete(interval);
    }
  };
}

function noopSubscribe() {
  return () => {};
}

function getStaticNow() {
  return 0;
}

function getServerNow() {
  return Date.now();
}

/**
 * Shared wall-clock timestamp updated on a single interval per cadence across all callers.
 * Each cadence owns an isolated snapshot so fast buckets never mutate slower subscribers.
 * Pass `interval = 0` to disable ticking without changing hook call order.
 */
export function useNow(interval = 5_000): number {
  const subscribe = useCallback(
    (listener: () => void) =>
      interval > 0 ? subscribeToInterval(interval, listener) : noopSubscribe(),
    [interval],
  );
  const getSnapshot = useCallback(
    () => (interval > 0 ? getBucket(interval).now : getStaticNow()),
    [interval],
  );
  return useSyncExternalStore(subscribe, getSnapshot, getServerNow);
}

const MINUTE_MS = 60_000;
const HOUR_MS = 3_600_000;
const DAY_MS = 86_400_000;

/**
 * Picks a refresh interval matched to how often `formatRelativeTime(timestamp, now)` can change:
 * 5 s under a minute, 30 s under an hour, 5 min under a day, 1 h beyond a day.
 */
export function adaptiveIntervalFor(timestamp: number, now: number): number {
  if (timestamp <= 0) return 0;
  const age = Math.max(0, now - timestamp);
  if (age < MINUTE_MS) return 5_000;
  if (age < HOUR_MS) return 30_000;
  if (age < DAY_MS) return 5 * MINUTE_MS;
  return HOUR_MS;
}

/**
 * Shared clock whose refresh rate slows automatically as `timestamp` ages.
 * Maintains an isolated per-hook monotonic snapshot updated only when this hook's own bucket
 * ticks or its `timestamp` subscription rebinds, avoiding cross-bucket snapshot tearing.
 */
export function useAdaptiveNow(timestamp: number): number {
  const snapshotRef = useRef<number | undefined>(undefined);

  const subscribe = useCallback(
    (onStoreChange: () => void) => {
      const current = Date.now();
      if (snapshotRef.current === undefined || current > snapshotRef.current) {
        snapshotRef.current = current;
        onStoreChange();
      }

      let currentInterval = adaptiveIntervalFor(timestamp, snapshotRef.current);
      if (currentInterval === 0) return () => {};

      let unsubscribe = () => {};
      const onTick = () => {
        const bucketNow = getBucket(currentInterval).now;
        if (snapshotRef.current === undefined || bucketNow > snapshotRef.current) {
          snapshotRef.current = bucketNow;
        }
        const nextInterval = adaptiveIntervalFor(timestamp, snapshotRef.current);
        if (nextInterval !== currentInterval) {
          unsubscribe();
          currentInterval = nextInterval;
          if (currentInterval > 0) {
            unsubscribe = subscribeToInterval(currentInterval, onTick);
          }
        }
        onStoreChange();
      };

      unsubscribe = subscribeToInterval(currentInterval, onTick);
      return () => unsubscribe();
    },
    [timestamp],
  );

  const getSnapshot = useCallback(() => {
    if (snapshotRef.current === undefined) {
      snapshotRef.current = Date.now();
    }
    return snapshotRef.current;
  }, []);

  return useSyncExternalStore(subscribe, getSnapshot, getServerNow);
}
