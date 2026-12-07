export const PLAT_LABELS = {
  setup: 'Setup / LFS',
  webgl: 'WebGL',
  linux64: 'Linux',
  win64: 'Windows',
  macos: 'macOS',
};

const dtFormatter = new Intl.DateTimeFormat('ja-JP', {
  month: '2-digit',
  day: '2-digit',
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  hour12: false,
});

export function fmtTime(iso) {
  if (!iso) return '-';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return dtFormatter.format(d);
}

export function fmtDur(startIso, endIso, isRunning, nowMs = Date.now()) {
  if (!startIso) return '-';
  const s = Date.parse(startIso);
  const e = isRunning ? nowMs : Date.parse(endIso || startIso);
  if (Number.isNaN(s) || Number.isNaN(e)) return '-';
  const sec = Math.max(0, Math.floor((e - s) / 1000));
  const m = Math.floor(sec / 60);
  const r = sec % 60;
  return `${m}m ${String(r).padStart(2, '0')}s`;
}

export function safeUrl(u) {
  if (!u || typeof u !== 'string') return '#';
  const s = u.trim();
  if (s.startsWith('/') && !s.startsWith('//')) return s;
  try {
    const parsed = new URL(s);
    if (parsed.protocol === 'https:' || parsed.protocol === 'http:') return s;
  } catch (_) {}
  return '#';
}

export function splitHighlight(text, query) {
  if (!query) return [{ text, match: false }];
  const qEsc = query.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const re = new RegExp(`(${qEsc})`, 'gi');
  return String(text ?? '')
    .split(re)
    .filter((p) => p.length > 0)
    .map((p) => ({ text: p, match: p.toLowerCase() === query.toLowerCase() }));
}
