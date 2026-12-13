import { gmtLabel, shiftToTz, tzOffsetMinutes } from "./timezone";

export function formatBytes(value: number | null | undefined): string {
  if (value === null || value === undefined || Number.isNaN(Number(value))) return "NA";
  const units = ["B", "KB", "MB", "GB", "TB", "PB"];
  let size = Math.max(0, Number(value));
  let index = 0;
  while (size >= 1024 && index < units.length - 1) {
    size /= 1024;
    index += 1;
  }
  const digits = index === 0 ? 0 : size >= 10 ? 1 : 2;
  return `${size.toFixed(digits)} ${units[index]}`;
}

// formatBytesCompact is the table variant: nine numeric columns on one row do
// not have space for "190.6 MB", and at a glance the unit letter carries the
// magnitude just as well as the word does.
export function formatBytesCompact(value: number | null | undefined): string {
  if (value === null || value === undefined || Number.isNaN(Number(value))) return "—";
  let size = Math.max(0, Number(value));
  if (size === 0) return "0";
  const units = ["", "K", "M", "G", "T", "P"];
  let index = 0;
  while (size >= 1024 && index < units.length - 1) {
    size /= 1024;
    index += 1;
  }
  const digits = size >= 100 || index === 0 ? 0 : size >= 10 ? 0 : 1;
  return `${size.toFixed(digits)}${units[index]}`;
}

export function formatRate(bytesPerSec: number | null | undefined): string {
  if (bytesPerSec === null || bytesPerSec === undefined) return "NA";
  return `${formatBytes(bytesPerSec)}/s`;
}

export function percentFor(used: number, limit: number): number | null {
  if (limit <= 0) return null;
  return Math.min(100, Math.max(0, (used / limit) * 100));
}

export function percentText(value: number | null): string {
  if (value === null) return "Unlimited";
  return `${Math.round(value)}%`;
}

export function tone(percent: number | null): string {
  if (percent !== null && percent >= 90) return " danger";
  if (percent !== null && percent >= 75) return " warn";
  return "";
}

// packagePercent is how much of a bar the traffic package covers: the tail of
// the track from the configured limit to the allowance in force. It is the
// share of the limit, not of the usage, so it stays put while the fill grows.
export function packagePercent(limit: number, pkg: number | undefined): number {
  if (limit <= 0 || !pkg || pkg <= 0) return 0;
  return Math.min(100, (pkg / limit) * 100);
}

export function barStyle(percent: number | null, color: string, pkgPercent = 0): Record<string, string> {
  return {
    "--value": String(percent === null ? 0 : percent),
    "--bar": color,
    "--pkg": String(pkgPercent),
  };
}

export function formatDateTime(value: string | number | Date): string {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "NA";
  const text = shiftToTz(date).toLocaleString("en-US", { hour12: false, timeZone: "UTC" });
  return `${text} ${gmtLabel(tzOffsetMinutes.value)}`;
}

// A node's headline usage: the fullest of whichever quotas it has, or null when
// it has none. It decides the ring on the traffic card, the running/limited
// pill, and the fleet's online count in the sidebar, so it is computed once
// rather than three ways that agree today.
export function peakPercent(source: {
  inUsedBytes: number; inLimitBytes: number;
  outUsedBytes: number; outLimitBytes: number;
  totalUsedBytes: number; totalLimitBytes: number;
}): number | null {
  const configured = [
    percentFor(source.inUsedBytes, source.inLimitBytes),
    percentFor(source.outUsedBytes, source.outLimitBytes),
    percentFor(source.totalUsedBytes, source.totalLimitBytes),
  ].filter((p): p is number => p !== null);
  if (configured.length === 0) return null;
  return Math.max(...configured);
}

// relayCutoffFor is the relay cutoff of one dashboard source: the share of its
// quota it may use before it stops relaying for other nodes. It is null for a
// node that relays for nobody, and for a hub that did not report one, so a card
// only says anything about relaying when there is a relay to speak of.
export function relayCutoffFor(
  topology: { relay: string; trafficRatio?: number }[] | undefined,
  sourceKey: string,
): number | null {
  const link = (topology ?? []).find((l) => l.relay === sourceKey && (l.trafficRatio ?? 0) > 0);
  return link ? Math.min(100, link.trafficRatio!) : null;
}

// relayCutoffReached mirrors the hub's own test: any quota that has a limit
// and has used at least `cutoff` percent of it. It is compared as a product so
// a share that sits exactly on the cutoff reads the same way on both sides.
export function relayCutoffReached(source: Parameters<typeof peakPercent>[0], cutoff: number): boolean {
  const reached = (used: number, limit: number) => limit > 0 && used * 100 >= limit * cutoff;
  return (
    reached(source.inUsedBytes, source.inLimitBytes) ||
    reached(source.outUsedBytes, source.outLimitBytes) ||
    reached(source.totalUsedBytes, source.totalLimitBytes)
  );
}

export function isLimited(source: Parameters<typeof peakPercent>[0]): boolean {
  const peak = peakPercent(source);
  return peak !== null && peak >= 100;
}
