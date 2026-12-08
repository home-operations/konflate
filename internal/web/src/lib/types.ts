// Mirrors internal/api (pr.go, response.go, diff.go). The Go package doc notes
// these types are the contract.

export type JobStatus = 'pending' | 'running' | 'ready' | 'error';

export interface Label {
  name: string;
  color?: string; // hex without '#'; absent when the forge gives no color
}

export interface PR {
  number: number;
  title: string;
  author: string;
  authorAvatar?: string; // same-origin /api/avatar proxy path, or absent
  createdAt?: string; // when the PR was opened on the forge
  state: string;
  open: boolean; // normalized open flag (forge state strings differ)
  merged?: boolean; // closed via merge (vs abandoned)
  draft: boolean;
  headRef: string;
  headSha: string;
  baseRef: string;
  fork: boolean; // head is in a different repo than the base (an untrusted cross-repo PR)
  labels: Label[] | null;
  url: string;
}

export interface Signals {
  resources: number;
  caution: number; // caution-tier warnings (advisory → neutral check)
  blocking: number; // blocking-tier warnings (fail the check), e.g. image-not-found
  images: number;
  failures: number; // render failures on either side
  routine: boolean; // only image/chart-version changed, nothing flagged
}

// CheckRollup is the PR head's rolled-up CI status (the forge's red/amber/green).
// state is '' (CheckNone) only on a clearing websocket event; PRStatus.checks is
// absent when there are no checks, so a present rollup always has a real state.
export type CheckState = 'pending' | 'success' | 'failure';
export interface CheckRollup {
  state: CheckState | '';
  total: number;
  passed: number;
  failed: number;
}

export interface PRStatus extends PR {
  status: JobStatus;
  error?: string;
  refreshError?: string; // last re-render failed, but a prior diff is still shown
  updatedAt: string;
  closedAt?: string; // set once merged; UI groups these below open PRs
  signals?: Signals;
  checks?: CheckRollup; // PR-head CI rollup; absent when no checks were reported
  mergeCommand?: string; // "copy to merge" CLI command; set only for open PRs when enabled
  hidden?: boolean; // excluded by the PR filter — listed (greyed, under the "hidden" pill) but never rendered
}

export interface DiffSummary {
  changed: number;
  added: number;
  removed: number;
}

export interface Impact {
  resources: number;
  parents: number;
  namespaces: string[] | null;
  crds: number;
}

export interface ImageChange {
  name: string;
  from: string;
  to: string;
  refs: string[] | null;
  // Registry verdict on `to` from image verification; absent = unverified
  // (verification off, a fork PR, a removal, or the registry didn't answer).
  upstream?: 'found' | 'missing';
}

export interface RenderFailure {
  parent: string;
  message: string;
  // Where it failed; absent on 'render incomplete' entries (whose message
  // names the side when flate's error does) and on persisted diffs that record
  // no side. Every failure fails the check, whichever side it is on.
  side?: 'base' | 'head' | 'both';
}

export interface Warning {
  level: 'caution' | 'blocking';
  rule: string;
  resource: string;
  detail: string;
}

export interface DiffTreeItem {
  id: string;
  name: string;
  status: string;
  add: number;
  del: number;
}

export interface DiffTreeKind {
  kind: string;
  items: DiffTreeItem[];
}

export interface DiffTreeParent {
  label: string;
  kinds: DiffTreeKind[];
}

export interface UnifiedRow {
  hunk?: boolean;
  folded?: boolean;
  fold?: string;
  count?: number;
  kind?: 'ctx' | 'add' | 'del';
  oldNo?: number;
  newNo?: number;
  html?: string;
}

export interface SideCell {
  kind: 'ctx' | 'add' | 'del' | 'blank';
  no?: number;
  html?: string;
}

export interface SideRow {
  hunk?: boolean;
  folded?: boolean;
  fold?: string;
  count?: number;
  left: SideCell;
  right: SideCell;
}

export interface DiffResource {
  id: string;
  title: string;
  kind: string;
  name: string;
  parent: string;
  status: string;
  add: number;
  del: number;
  unified: UnifiedRow[];
  side: SideRow[];
}

export interface DiffResult {
  prNumber: number;
  headSha: string;
  summary: DiffSummary;
  impact: Impact;
  images: ImageChange[] | null;
  failures: RenderFailure[] | null;
  warnings: Warning[] | null;
  routine: boolean; // only image/chart-version metadata changed, nothing flagged (diff-shape, not a safety verdict)
  chromaCss: string;
  tree: DiffTreeParent[] | null;
  resources: DiffResource[] | null;
  truncated?: number; // resources omitted because the diff exceeded the render cap; 0/absent = complete
  withheld?: number; // parents whose changes were left out because a side couldn't render them, not counting those listed in failures
}

export interface DiffEnvelope {
  status: JobStatus;
  pr: PR;
  diff?: DiffResult;
  error?: string;
  refreshError?: string; // last re-render failed; diff is the last-good render
  mergeCommand?: string; // "copy to merge" CLI command; set only for open PRs when enabled
  hidden?: boolean; // excluded by the PR filter — not rendered (the review shows a notice)
}

// Discriminated on `type`: a "status" event always carries a status (and maybe
// an error); a "removed" event is just the PR number. This lets the handler
// narrow on `ev.type` instead of asserting `status` is present.
export type WSEvent =
  | { type: 'status'; number: number; status: JobStatus; error?: string }
  | { type: 'removed'; number: number }
  | { type: 'checks'; number: number; checks: CheckRollup }
  | { type: 'sync'; sync: SyncStatus };

// Why a forge poll failed: a rate limit shows a countdown + token hint, a generic
// error doesn't. Mirrors api.SyncReason.
export type SyncReason = 'rate_limited' | 'error';

// Forge-polling health. Surfaced on Meta (initial load) and pushed as a "sync"
// WSEvent (live); the UI shows a banner when ok is false instead of a misleading
// empty PR list.
export interface SyncStatus {
  ok: boolean;
  reason?: SyncReason;
  message?: string; // human-readable detail for the banner
  retryAt?: number; // Unix seconds the rate limit resets (rate_limited only)
}

// Features mirrors the backend's api.Features — which optional capabilities are
// active. Forge-cost read features turn off on an anonymous instance, so the UI
// hides what the backend won't feed.
export interface Features {
  checks: boolean; // forge CI-status polling + the check pill (off when anonymous)
}

export interface Meta {
  forge: string;
  repo: string;
  repoUrl?: string; // the repo's web page on its forge (the header links to it)
  version?: string; // konflate build version ("dev" for local builds)
  refreshIntervalSeconds: number;
  sync?: SyncStatus; // present (ok=false) only when the last forge poll failed
  features: Features; // instance capability gates the UI honors (see api.Features)
}
