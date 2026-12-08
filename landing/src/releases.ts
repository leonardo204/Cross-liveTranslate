/**
 * 릴리즈 노트 — GitHub Releases 를 받아 KV 에 보관하고 랜딩에 그린다.
 *
 * 갱신 방식(세 가지):
 *   ① GitHub webhook(release 이벤트)이 POST /hooks/github 로 온다. 서명(X-Hub-Signature-256,
 *      HMAC-SHA256, 시크릿 GITHUB_WEBHOOK_SECRET)을 확인한 뒤 본문에 든 release 를 KV 목록에 반영한다.
 *      (API 를 다시 부르지 않는다. Cloudflare 출구 IP 는 인증 없는 GitHub API 한도에 자주 걸린다.)
 *   ② webhook 이 빠져도 따라잡도록 cron(6시간마다)이 전체 목록을 다시 받는다. API 가 막히면
 *      기존 목록을 그대로 둔다. GITHUB_TOKEN 시크릿을 넣으면 한도 걱정이 없다.
 *   ③ KV 가 비어 있으면(첫 배포) 요청 중에 한 번 받아 온다(2초 제한).
 *
 * 화면은 KV 에서만 읽는다. 요청마다 GitHub API 를 부르지 않는다(인증 없는 호출은 시간당 60회 한도이고
 * Cloudflare 출구 IP 를 여러 사이트가 나눠 쓴다).
 */

export interface Release {
	tag: string;
	name: string;
	date: string; // ISO
	body: string; // markdown 원문
	url: string;
}

export interface ReleaseEnv {
	RELEASES: KVNamespace;
	GITHUB_WEBHOOK_SECRET?: string;
	/** 선택: GitHub API 한도를 늘리는 읽기 전용 토큰. 없어도 동작한다. */
	GITHUB_TOKEN?: string;
}

const API = "https://api.github.com/repos/leonardo204/Cross-liveTranslate/releases?per_page=50";
const KV_KEY = "releases:v1";
const FETCH_TIMEOUT_MS = 2_000;

interface GhRelease {
	tag_name: string;
	name: string | null;
	published_at: string | null;
	body: string | null;
	html_url: string;
	draft: boolean;
	prerelease: boolean;
}

/** GitHub 에서 공개 릴리즈 목록을 받아 최신순으로 돌려준다. 실패하면 throw. */
export async function fetchReleases(env: ReleaseEnv, timeoutMs = 10_000): Promise<Release[]> {
	const headers: Record<string, string> = {
		Accept: "application/vnd.github+json",
		"User-Agent": "live-translate-landing",
		"X-GitHub-Api-Version": "2022-11-28",
	};
	if (env.GITHUB_TOKEN) headers.Authorization = `Bearer ${env.GITHUB_TOKEN}`;
	const resp = await fetch(API, { headers, signal: AbortSignal.timeout(timeoutMs) });
	if (!resp.ok) throw new Error(`GitHub releases ${resp.status} ${(await resp.text()).slice(0, 200)}`);
	const list = (await resp.json()) as GhRelease[];
	return list
		.map(toRelease)
		.filter((r): r is Release => r !== null)
		.sort((a, b) => b.date.localeCompare(a.date));
}

function toRelease(r: GhRelease): Release | null {
	if (r.draft || r.prerelease || !r.published_at) return null;
	return {
		tag: r.tag_name,
		name: (r.name || r.tag_name).trim(),
		date: r.published_at,
		body: (r.body || "").trim(),
		url: r.html_url,
	};
}

async function readList(env: ReleaseEnv): Promise<Release[] | null> {
	try {
		const raw = await env.RELEASES.get(KV_KEY);
		if (!raw) return null;
		const s = JSON.parse(raw) as { list: Release[] };
		return Array.isArray(s.list) ? s.list : null;
	} catch {
		return null;
	}
}

async function writeList(env: ReleaseEnv, list: Release[]): Promise<void> {
	list.sort((a, b) => b.date.localeCompare(a.date));
	await env.RELEASES.put(KV_KEY, JSON.stringify({ at: Date.now(), list }));
}

/**
 * webhook 본문의 release 한 건을 목록에 반영한다. GitHub API 를 부르지 않는다
 * (Cloudflare 출구 IP 는 여러 사이트가 나눠 써서 인증 없는 API 한도에 자주 걸린다. 2026-12-08 실측 403).
 */
async function applyRelease(env: ReleaseEnv, action: string, gh: GhRelease): Promise<void> {
	const list = (await readList(env)) || [];
	const rest = list.filter((r) => r.tag !== gh.tag_name);
	const removed = action === "deleted" || action === "unpublished";
	const rel = removed ? null : toRelease(gh);
	if (rel) rest.push(rel);
	await writeList(env, rest);
	console.log("release applied", action, gh.tag_name, rel ? "kept" : "removed");
}

/** 목록을 다시 받아 KV 에 저장한다. 저장한 개수를 돌려준다. */
export async function refreshReleases(env: ReleaseEnv): Promise<number> {
	const list = await fetchReleases(env);
	await writeList(env, list);
	return list.length;
}

/** 화면용 목록. KV 가 비어 있을 때만 GitHub 를 짧게 기다린다. 실패하면 빈 배열. */
export async function loadReleases(env: ReleaseEnv, ctx?: ExecutionContext): Promise<Release[]> {
	const stored = await readList(env);
	if (stored) return stored;
	try {
		const list = await fetchReleases(env, FETCH_TIMEOUT_MS);
		const put = env.RELEASES.put(KV_KEY, JSON.stringify({ at: Date.now(), list }));
		if (ctx) ctx.waitUntil(put);
		else await put;
		return list;
	} catch (e) {
		console.log("release fetch failed", String(e));
		return [];
	}
}

// ─────────────────────────────────────────────────────────────
// webhook
// ─────────────────────────────────────────────────────────────

function hex(buf: ArrayBuffer): string {
	return [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, "0")).join("");
}

function safeEqual(a: string, b: string): boolean {
	if (a.length !== b.length) return false;
	let d = 0;
	for (let i = 0; i < a.length; i++) d |= a.charCodeAt(i) ^ b.charCodeAt(i);
	return d === 0;
}

async function validSignature(secret: string, body: string, header: string | null): Promise<boolean> {
	if (!header || !header.startsWith("sha256=")) return false;
	const key = await crypto.subtle.importKey("raw", new TextEncoder().encode(secret), { name: "HMAC", hash: "SHA-256" }, false, [
		"sign",
	]);
	const sig = await crypto.subtle.sign("HMAC", key, new TextEncoder().encode(body));
	return safeEqual("sha256=" + hex(sig), header);
}

/** POST /hooks/github. release 이벤트면 목록을 갱신한다. */
export async function handleWebhook(request: Request, env: ReleaseEnv, ctx: ExecutionContext): Promise<Response> {
	if (request.method !== "POST") return new Response("method not allowed", { status: 405 });
	if (!env.GITHUB_WEBHOOK_SECRET) return new Response("webhook not configured", { status: 503 });
	const body = await request.text();
	if (!(await validSignature(env.GITHUB_WEBHOOK_SECRET, body, request.headers.get("X-Hub-Signature-256")))) {
		return new Response("bad signature", { status: 401 });
	}
	const event = request.headers.get("X-GitHub-Event") || "";
	if (event === "ping") return new Response("pong", { status: 200 });
	if (event !== "release") return new Response("ignored", { status: 202 });
	let payload: { action?: string; release?: GhRelease };
	try {
		payload = JSON.parse(body);
	} catch {
		return new Response("bad json", { status: 400 });
	}
	if (!payload.release || !payload.release.tag_name) return new Response("no release", { status: 400 });
	await applyRelease(env, payload.action || "", payload.release);
	return new Response("ok", { status: 200 });
}

// ─────────────────────────────────────────────────────────────
// 화면
// ─────────────────────────────────────────────────────────────

export function esc(s: string): string {
	return s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");
}

/** 인라인: **굵게**, `코드`, [글](주소). 입력은 이미 escape 된 문자열이다. */
function inline(s: string): string {
	return s
		.replace(/`([^`]+)`/g, "<code>$1</code>")
		.replace(/\*\*([^*]+)\*\*/g, "<b>$1</b>")
		.replace(/\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g, '<a href="$2" rel="noopener">$1</a>');
}

/**
 * 릴리즈 본문(마크다운 일부)을 HTML 로 바꾼다. 쓰는 형식만 다룬다.
 *   "- 항목" / "* 항목" → 목록,  "## 제목" 또는 목록 앞의 한 줄 → 소제목,  나머지 → 문단.
 */
export function renderBody(md: string): string {
	const lines = md.replace(/\r\n/g, "\n").split("\n");
	const out: string[] = [];
	let inList = false;
	const close = () => {
		if (inList) out.push("</ul>");
		inList = false;
	};
	for (let i = 0; i < lines.length; i++) {
		const raw = lines[i].trim();
		if (!raw) {
			close();
			continue;
		}
		const li = raw.match(/^[-*]\s+(.*)$/);
		if (li) {
			if (!inList) out.push("<ul>");
			inList = true;
			out.push(`<li>${inline(esc(li[1]))}</li>`);
			continue;
		}
		close();
		const h = raw.match(/^#{1,6}\s+(.*)$/);
		const next = (lines[i + 1] || "").trim();
		if (h || /^[-*]\s+/.test(next)) {
			out.push(`<h4>${inline(esc(h ? h[1] : raw))}</h4>`);
		} else {
			out.push(`<p>${inline(esc(raw))}</p>`);
		}
	}
	close();
	return out.join("");
}

export function fmtDate(iso: string): string {
	const d = new Date(iso);
	if (isNaN(d.getTime())) return "";
	// 한국 시간 기준 날짜
	const k = new Date(d.getTime() + 9 * 3600 * 1000);
	return `${k.getUTCFullYear()}년 ${k.getUTCMonth() + 1}월 ${k.getUTCDate()}일`;
}

export function versionOf(r: Release): string {
	return r.tag.replace(/^v/, "");
}

/** 릴리즈 한 건(접고 펴는 블록). open 이면 펼친 채로 그린다. */
export function renderRelease(r: Release, open: boolean): string {
	const body = r.body ? renderBody(r.body) : "<p>변경 내용이 적혀 있지 않습니다.</p>";
	return `<details class="rel"${open ? " open" : ""}>
  <summary><span class="rel-v">v${esc(versionOf(r))}</span><span class="rel-d">${esc(fmtDate(r.date))}</span></summary>
  <div class="rel-body">${body}<p class="rel-link"><a href="${esc(r.url)}" rel="noopener">GitHub에서 보기</a></p></div>
</details>`;
}

export const RELEASE_CSS = `
.rel{background:#fff;border:1px solid var(--line,#E3E8F0);border-radius:14px;margin-top:12px;overflow:hidden}
.rel summary{list-style:none;cursor:pointer;display:flex;align-items:baseline;gap:12px;padding:16px 20px}
.rel summary::-webkit-details-marker{display:none}
.rel summary::after{content:"+";margin-left:auto;color:var(--faint,#8492A8);font-weight:700}
.rel[open] summary::after{content:"−"}
.rel-v{font-weight:800;font-size:17px;color:var(--ink,#1C2333)}
.rel-d{font-size:13px;color:var(--faint,#8492A8)}
.rel-body{padding:0 20px 18px;border-top:1px solid var(--line,#E3E8F0)}
.rel-body h4{font-size:15px;margin:16px 0 6px}
.rel-body p,.rel-body li{font-size:14.5px;color:var(--muted,#51607A);line-height:1.75;word-break:keep-all}
.rel-body ul{margin:4px 0 0 20px}
.rel-body p{margin-top:10px}
.rel-link{font-size:13px}
`;
