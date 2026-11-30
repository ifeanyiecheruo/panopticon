import type { ClipView } from '../api';

export interface DayGroup {
  day: string;
  clips: ClipView[];
}

/** A "clip" (the gallery item) is a contiguous run of segments, uniquely
 * identified on the controller by (phoneId, clipId). Gallery/Trash selection is
 * tracked as that pair joined with '|'. */
export function clipKey(c: Pick<ClipView, 'clipId' | 'phoneId'>): string {
  return c.phoneId + '|' + c.clipId;
}

/** The inclusive set of clip keys between `anchorKey` and `targetKey` in the
 * flat display order — for shift-click range selection. Falls back to just the
 * target when the anchor is missing. */
export function rangeKeys(clips: ClipView[], anchorKey: string | null, targetKey: string): Set<string> {
  const keys = clips.map(clipKey);
  const ti = keys.indexOf(targetKey);
  const ai = anchorKey ? keys.indexOf(anchorKey) : -1;
  if (ti < 0 || ai < 0) return new Set([targetKey]);
  const [lo, hi] = ai <= ti ? [ai, ti] : [ti, ai];
  return new Set(keys.slice(lo, hi + 1));
}

/** The clip key one step (`dir` = +1 / -1) from `current` in flat display
 * order, clamped to the ends — for arrow-key navigation. */
export function stepKey(clips: ClipView[], current: string | null, dir: 1 | -1): string | null {
  if (clips.length === 0) return null;
  const keys = clips.map(clipKey);
  const i = current ? keys.indexOf(current) : -1;
  const next = Math.max(0, Math.min(keys.length - 1, (i < 0 ? 0 : i) + dir));
  return keys[next];
}

/** The clip a play-through moves on to after the one at `idx`: the next
 * forward in time, which in the newest-first list is the *lower* index. Past
 * the newest it loops back to the oldest, so the play-through never stops.
 * Null with no other clip to move to (a single clip loops itself). */
export function clipAfter(clips: ClipView[], idx: number): ClipView | null {
  if (idx < 0 || clips.length < 2) return null;
  return clips[idx > 0 ? idx - 1 : clips.length - 1];
}

/** Where the selection goes once the `removed` clips leave the list (trashed,
 * restored, deleted): the next clip in play order after `fromKey` that wasn't
 * removed, else the nearest earlier one that wasn't, else nothing. `clips` is
 * newest-first (ListClips sorts DESC) and play order runs forward in time, so
 * "next" is toward *lower* indices. */
export function keyAfterRemoval(clips: ClipView[], removed: Set<string>, fromKey: string | null): string | null {
  const keys = clips.map(clipKey);
  let from = fromKey ? keys.indexOf(fromKey) : -1;
  if (from < 0) from = keys.findIndex((k) => removed.has(k));
  if (from < 0) return null;
  for (let i = from - 1; i >= 0; i--) if (!removed.has(keys[i])) return keys[i];
  for (let i = from + 1; i < keys.length; i++) if (!removed.has(keys[i])) return keys[i];
  return null;
}

/** The clip the viewer shows for a selection: the anchor when it's selected,
 * else any selected clip. */
export function viewerKeyOf(selectedKeys: Set<string>, anchorKey: string | null): string | null {
  return anchorKey && selectedKeys.has(anchorKey) ? anchorKey : [...selectedKeys][0] ?? null;
}

/** `clips` with `key` marked watched - the local echo of MarkClipWatched, so
 * the tile's border appears without waiting for a refetch. */
export function withWatched(clips: ClipView[] | null, key: string): ClipView[] | null {
  return clips?.map((c) => (clipKey(c) === key && !c.watched ? ({ ...c, watched: true } as ClipView) : c)) ?? null;
}

/** `selected` without the keys that are no longer in `clips` - a background
 * refresh can drop a clip (trashed from elsewhere). Returns `selected` itself
 * when nothing was dropped, so callers can skip a no-op state update. */
export function pruneSelection(clips: ClipView[], selected: Set<string>): Set<string> {
  const present = new Set(clips.map(clipKey));
  const kept = [...selected].filter((k) => present.has(k));
  return kept.length === selected.size ? selected : new Set(kept);
}

/** Whether a refetched list differs from what is painted, so an unchanged
 * poll doesn't re-render the gallery. */
export function sameClips(a: ClipView[] | null, b: ClipView[]): boolean {
  return a !== null && JSON.stringify(a) === JSON.stringify(b);
}

export function groupByDay(clips: ClipView[]): DayGroup[] {
  const byDay = new Map<string, ClipView[]>();
  for (const c of clips) {
    const day = new Date(c.startedAtMs).toLocaleDateString(undefined, {
      month: 'short',
      day: 'numeric',
      year: 'numeric',
    });
    if (!byDay.has(day)) byDay.set(day, []);
    byDay.get(day)!.push(c);
  }
  return Array.from(byDay.entries()).map(([day, dayClips]) => ({ day, clips: dayClips }));
}
