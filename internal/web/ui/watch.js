// The Watched tab: a cinema-style surface for choosing what to watch.
// Posters and info come from TMDB through the app; playback goes to VLC
// (phase 2 adds the in-page player); nothing is ever deleted from this PC
// unless its verified Telegram copy exists — the server checks, the page
// reports what was kept and why.

// W is the tab's state. `titles` is the merged list from the server; the rest
// is what the page is showing right now.
const W = {
	titles: [],
	raw: null,
	q: "",
	filter: "all",
	sort: "added",
	cloud: false,
	detailFolder: null,
	detail: null,
	detailCache: {}, // folder -> the /api/watch/title answer
	timer: null,
	topBuilt: false,
};

const wEsc = (s) => String(s ?? "").replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c]));
const wPad = (n) => String(n).padStart(2, "0");

// watchDetailData fetches a title's detail answer, remembering it so the
// hero and repeated opens don't refetch.
async function watchDetailData(folder) {
	if (W.detailCache[folder]) return W.detailCache[folder];
	const d = await api("/api/watch/title?folder=" + encodeURIComponent(folder));
	W.detailCache[folder] = d;
	return d;
}

// watchForgetDetailCache drops a title's remembered detail after an action.
function watchForgetDetailCache(folder) {
	if (folder) delete W.detailCache[folder];
	else W.detailCache = {};
}

// ---- data ----

async function loadWatched() {
	clearTimeout(W.timer);
	try {
		const d = await api("/api/watch/list");
		W.raw = d;
		W.titles = d.titles || [];
		renderWatch();
	watchRestoreAfterRender();
		// playback changes the numbers and TMDB lookups land in the
		// background; ask again a little later while either is true
		if (d.pending || W.titles.some((t) => t.state === "watching")) {
			W.timer = setTimeout(() => {
				if (tab === "watched" && !W.detailFolder) loadWatched();
			}, 10000);
		}
	} catch (e) {
		toast(e.message);
	}
}

function watchCount(t) {
	const eps = [];
	for (const sn of t.seasons || []) for (const f of sn.episodes || []) eps.push(f);
	return t.files && t.files.length ? { vids: t.files, total: t.files.length } : { vids: eps, total: eps.length };
}

function watchSeenCount(t) {
	const { vids } = watchCount(t);
	return vids.filter((f) => f.watched).length;
}

function watchPct(t) {
	const { vids, total } = watchCount(t);
	if (!total) return 0;
	if (t.state === "done") return 100;
	let started = 0, done = 0, best = 0;
	for (const f of vids) {
		if (f.watched) { done++; continue; }
		if (f.pos > 5000 && f.dur > 0) {
			started++;
			best = Math.max(best, Math.min(0.95, f.pos / f.dur));
		}
	}
	if (started) return Math.round(((done + best) / total) * 100);
	return Math.round((done / total) * 100);
}

// resumeFile is the file to open when the owner presses Resume: the one
// playback left off on.
function watchResume(t) {
	const { vids } = watchCount(t);
	return vids.find((f) => f.disk && !f.watched && f.pos > 5000 && f.dur) || null;
}

// playFile is what Play opens: the resume file, else the next unwatched one
// that is here, else the first one here.
function watchPlayFile(t) {
	const { vids } = watchCount(t);
	return (
		watchResume(t) ||
		vids.find((f) => f.disk && !f.watched) ||
		vids.find((f) => f.disk) ||
		null
	);
}

function watchFiltered() {
	let ts = W.titles.slice();
	if (!W.cloud) ts = ts.filter((t) => t.localSize > 0 || t.state);
	if (W.filter === "watching") ts = ts.filter((t) => t.state === "watching");
	if (W.filter === "notstarted") ts = ts.filter((t) => !t.state);
	if (W.filter === "watched") ts = ts.filter((t) => t.state === "done" || (watchCount(t).total > 0 && watchSeenCount(t) === watchCount(t).total));
	if (W.q) {
		const q = W.q.toLowerCase();
		ts = ts.filter((t) => (t.title || "").toLowerCase().includes(q));
	}
	if (W.sort === "name") ts.sort((a, b) => (a.title || "").localeCompare(b.title || ""));
	else if (W.sort === "year") ts.sort((a, b) => (b.year || 0) - (a.year || 0));
	else ts.sort((a, b) => (b.newest || 0) - (a.newest || 0));
	return ts;
}

// ---- the surface ----

function renderWatchStats() {
	const host = document.getElementById("watchStats");
	if (!host) return;
	const st = (W.raw && W.raw.stats) || { hours: 0, finished: 0 };
	replace(host, el("div", { class: "wstats" },
		el("span", {}, "⏱ ≈ ", el("b", {}, st.hours.toFixed(1) + " h"), " watched this month"),
		el("span", {}, "✔ ", el("b", {}, String(st.finished)), " titles finished")));
}

function renderWatch() {
	if (!W.topBuilt) buildWatchTop();
	renderWatchStats();
	const ts = watchFiltered();
	renderWatchHero(ts);
	renderWatchRows(ts);
}

// ---- remembered filter, sort and scroll ----

function watchSavePrefs() {
	try {
		localStorage.setItem("tgvault.watch", JSON.stringify({
			filter: W.filter, sort: W.sort, cloud: W.cloud, q: W.q, y: window.scrollY,
		}));
	} catch { /* private mode etc. */ }
}

function watchRestoreAfterRender() {
	if (W.restoreY === undefined) return;
	const y = W.restoreY;
	W.restoreY = undefined;
	requestAnimationFrame(() => window.scrollTo(0, y));
}

setInterval(() => {
	if (tab === "watched" && !W.detailFolder && !WP.open) watchSavePrefs();
}, 3000);

function buildWatchTop() {
	W.topBuilt = true;
	const top = $("watchTop");
	const search = el("input", {
		class: "wsearch", type: "search", placeholder: "Search your titles…",
		oninput: (ev) => { W.q = ev.target.value.trim(); watchSavePrefs(); renderWatch(); },
	});
	const filter = el("select", { onchange: (ev) => { W.filter = ev.target.value; watchSavePrefs(); renderWatch(); } },
		el("option", { value: "all" }, "All"),
		el("option", { value: "watching" }, "Watching"),
		el("option", { value: "notstarted" }, "Not started"),
		el("option", { value: "watched" }, "Watched"));
	const sort = el("select", { onchange: (ev) => { W.sort = ev.target.value; watchSavePrefs(); renderWatch(); } },
		el("option", { value: "added" }, "Recently added"),
		el("option", { value: "name" }, "Name"),
		el("option", { value: "year" }, "Year"));
	const cloud = el("label", {},
		el("input", { type: "checkbox", onchange: (ev) => { W.cloud = ev.target.checked; watchSavePrefs(); renderWatch(); } }),
		"Show titles not on this PC");
	const surprise = el("button", { id: "watchSurprise", class: "wd-mini", type: "button",
		title: "Pick something unwatched from what is on this PC",
		onclick: () => {
			const pool = W.titles.filter((t) => t.localSize > 0 && t.state !== "done" && watchPlayFile(t));
			if (!pool.length) { toast("Nothing unwatched is on this PC yet."); return; }
			const pick = pool[Math.floor(Math.random() * pool.length)];
			toast("How about " + (pick.title || "this") + "?");
			openWatchDetail(pick.folder);
		} }, "🎲 Surprise me");
	const count = el("span", { class: "watch-count", id: "watchCount" });
	try {
		const saved = JSON.parse(localStorage.getItem("tgvault.watch") || "{}");
		if (saved.filter) { W.filter = saved.filter; filter.value = saved.filter; }
		if (saved.sort) { W.sort = saved.sort; sort.value = saved.sort; }
		if (saved.cloud) { W.cloud = saved.cloud; cloud.querySelector("input").checked = true; }
		if (saved.q) { W.q = saved.q; search.value = saved.q; }
	} catch { /* ignore */ }
	const ffBtn = el("button", { id: "watchFF", class: "wd-mini", type: "button", title: "Downloads ffmpeg once (~100 MB), so files the browser can't decode play in the page",
		onclick: async () => {
			try {
				await api("/api/watch/ffmpeg", {});
				toast("Downloading ffmpeg in the background…");
				setTimeout(loadWatched, 5000);
			} catch (e) { toast(e.message); }
		} }, "Get ffmpeg — for in-page playing");
	replace(top, search, filter, sort, cloud, surprise, count, ffBtn);
}

function wposter(t, size) {
	if (t.poster) {
		const img = el("img", { loading: "lazy", alt: "",
			src: `/api/mb/img?p=${encodeURIComponent(t.poster)}&s=${size}` });
		img.addEventListener("load", () => img.parentElement && img.parentElement.classList.remove("shimmer"));
		img.addEventListener("error", () => img.remove());
		return img;
	}
	return null;
}

function wcard(t) {
	const pct = watchPct(t);
	const sub = t.kind === "show"
		? `${watchSeenCount(t)} of ${watchCount(t).total} watched`
		: t.year ? String(t.year) : "";
	const next = t.kind === "show" && t.next
		? `Next: S${wPad(t.next.season)}E${wPad(t.next.episode)}`
		: t.state === "done" ? "Watched" : "";
	return el("div", { class: "wcard", tabindex: "0", onclick: () => openWatchDetail(t.folder), title: t.title },
		el("div", { class: "wcard-img shimmer" },
			wposter(t, "w342"),
			el("div", { class: "wcard-grad" }),
			next ? el("div", { class: "wcard-next" }, next) : null,
			el("div", { class: "wcard-txt" },
				el("div", { class: "wcard-title" }, t.title || "(unnamed)"),
				el("div", { class: "wcard-sub" }, sub)),
			el("div", { class: "wbar" }, el("i", { style: `width:${pct}%` }))));
}

function wrow(title, hint, cards, extraHead) {
	if (!cards.length) return null;
	return el("div", { class: "wrow" },
		el("div", { class: "wrow-head" }, el("h2", {}, title),
			hint ? el("span", { class: "whint" }, hint) : null,
			extraHead || null,
			extraHead ? null : el("span", { class: "spacer", style: "flex:1" })),
		el("div", { class: "wrow-cards" }, cards));
}

// heroTitle is the title to feature: the in-progress one furthest along,
// else a watching show's next episode, else the first not-started title here.
function heroTitle(ts) {
	const watching = ts.filter((t) => t.state === "watching");
	const resume = watching.map((t) => ({ t, f: watchResume(t) })).filter((x) => x.f);
	if (resume.length) {
		resume.sort((a, b) => (b.f.pos / b.f.dur) - (a.f.pos / a.f.dur));
		return resume[0].t;
	}
	const withNext = watching.find((t) => t.next && t.next.local);
	if (withNext) return withNext;
	return watching[0] || ts.find((t) => !t.state && watchPlayFile(t)) || null;
}

function renderWatchHero(ts) {
	const host = $("watchHero");
	const t = heroTitle(ts);
	if (!t) {
		replace(host, el("div", { class: "wd-empty" },
			W.titles.length ? "Nothing of the library is on this PC yet." :
				"Nothing in the library yet. Sort something in Movies & shows first."));
		return;
	}
	const f = watchPlayFile(t);
	const resuming = !!watchResume(t);
	const label = resuming ? "Resume" : "Play";
	const hero = el("div", { class: "watch-hero" },
		el("div", { class: "wh-bg", id: "whBg" }),
		el("div", { class: "wh-fade" }),
		el("div", { class: "wh-body" },
			el("h1", {}, t.title || "(unnamed)"),
			el("div", { class: "wh-meta", id: "whMeta" },
				[t.kind === "show" && t.next ? `Next: S${wPad(t.next.season)}E${wPad(t.next.episode)}` : null,
					t.year ? String(t.year) : null, watchPct(t) + "%"].filter(Boolean).join(" · ")),
			el("p", { class: "wh-over", id: "whOver" }, "…"),
			el("div", { class: "wh-actions" },
				el("button", { class: "wh-play", type: "button", onclick: (ev) => { ev.stopPropagation(); openWatchPlayer(t, f); } }, "▶ ", label),
				el("button", { class: "wh-ghost", type: "button", onclick: (ev) => { ev.stopPropagation(); openWatchDetail(t.folder); } }, "Browse episodes"))));
	replace(host, hero);
	// the backdrop and the words come from the detail answer, in the background
	watchDetailData(t.folder).then((d) => {
		if (!d || W.raw === null) return;
		const det = d.detail || {};
		const bg = host.querySelector("#whBg");
		if (bg && det.backdrop) bg.style.backgroundImage = `url(/api/mb/img?p=${encodeURIComponent(det.backdrop)}&s=w780)`;
		else if (bg && t.poster) bg.style.backgroundImage = `url(/api/mb/img?p=${encodeURIComponent(t.poster)}&s=w780)`;
		const over = host.querySelector("#whOver");
		if (over && det.overview) over.textContent = det.overview;
		const meta = host.querySelector("#whMeta");
		if (meta) {
			const bits = [meta.textContent];
			if (det.runtime) bits.splice(1, 0, `${det.runtime} min`);
			if (det.rating) bits.splice(1, 0, `★ ${det.rating.toFixed(1)}`);
			meta.textContent = bits.filter(Boolean).join(" · ");
		}
	});
}

function renderWatchRows(ts) {
	const rows = [];
	const continueRow = ts.filter((t) => t.state === "watching");
	if (continueRow.length) rows.push(wrow("Continue watching", null, continueRow.map(wcard)));
	const fresh = ts.filter((t) => !t.state).slice(0, 14);
	if (fresh.length) rows.push(wrow("Recently added", null, fresh.map(wcard)));
	const shows = ts.filter((t) => t.kind === "show" && t.state !== "done" && !continueRow.includes(t));
	if (shows.length) rows.push(wrow("Shows", null, shows.map(wcard)));
	const movies = ts.filter((t) => t.kind === "movie" && t.state !== "done" && !continueRow.includes(t));
	if (movies.length) rows.push(wrow("Movies", null, movies.map(wcard)));
	// what is finished and safely backed up, so its space can come back
	const freeable = ts.filter((t) => t.freeTitle || t.freeSeasons);
	if (freeable.length) {
		const paths = [];
		for (const t of freeable) {
			if (t.freeTitle) paths.push({ path: t.folder, what: `${t.title} (${bytes(t.freeTitle.bytes)})` });
			for (const [n, fi] of Object.entries(t.freeSeasons || {})) {
				paths.push({ path: `${t.folder}/Season ${wPad(+n)}`, what: `${t.title} — Season ${n} (${bytes(fi.bytes)})` });
			}
		}
		const total = freeable.reduce((sum, t) => {
			let b = t.freeTitle ? t.freeTitle.bytes : 0;
			for (const fi of Object.values(t.freeSeasons || {})) b += fi.bytes;
			return sum + b;
		}, 0);
		const freeAll = el("button", { class: "wd-mini danger wrow-free-all", type: "button",
			onclick: () => watchFreeAll(paths, total) }, `Free all — ${bytes(total)}`);
		rows.push(wrow("Ready to free up", "finished and verified in your backup", freeable.map(wcard), freeAll));
	}
	const count = $("watchCount");
	if (count) count.textContent = `${ts.length} of ${W.titles.length} titles`;
	const ff = $("watchFF");
	if (ff) {
		const need = W.titles.some((t) => (t.files || []).concat(...(t.seasons || []).map((sn) => sn.episodes || []))
			.some((f) => f.disk && f.play === "vlc"));
		ff.hidden = W.raw && W.raw.ffmpeg ? true : !need;
		ff.disabled = !!(W.raw && W.raw.ffmpegBusy);
		ff.textContent = W.raw && W.raw.ffmpegBusy ? "Downloading ffmpeg…" : "Get ffmpeg — for in-page playing";
	}
	replace($("watchRows"), rows.length ? rows : el("div", { class: "wd-empty" }, "Nothing matches."));
}
// ---- the detail overlay ----

async function watchDetailData(folder) {
	if (W.detailCache[folder]) return W.detailCache[folder];
	try {
		const d = await api("/api/watch/title?folder=" + encodeURIComponent(folder));
		W.detailCache[folder] = d;
		return d;
	} catch (e) {
		toast(e.message);
		return null;
	}
}

function watchForgetDetailCache(folder) {
	delete W.detailCache[folder];
}

async function openWatchDetail(folder) {
	W.detailFolder = folder;
	const host = $("watchDetail");
	host.hidden = false;
	document.body.style.overflow = "hidden";
	replace(host, el("div", { class: "wd-sheet" },
		el("div", { class: "wd-hero shimmer", style: "min-height:280px" })));
	const d = await watchDetailData(folder);
	if (W.detailFolder !== folder) return; // closed or switched meanwhile
	if (!d) { closeWatchDetail(); return; }
	W.detail = d;
	renderWatchDetail();
}

function closeWatchDetail() {
	W.detailFolder = null;
	W.detail = null;
	$("watchDetail").hidden = true;
	document.body.style.overflow = "";
}

function wdMetaLine(t, det) {
	const bits = [];
	if (t.year) bits.push(String(t.year));
	if (det.rating) bits.push(`★ ${det.rating.toFixed(1)}`);
	if (det.runtime) bits.push(`${det.runtime} min`);
	if (det.status) bits.push(det.status);
	if (det.genres && det.genres.length) bits.push(det.genres.slice(0, 3).join(", "));
	return bits.join(" · ");
}

// epRows turns the detail answer into what each episode row needs. A file may
// hold several episodes; each listed episode shows its own row.
function watchEpRows(d) {
	const out = [];
	for (const sn of d.seasons || []) {
		const eps = (sn.episodes || []).map((e) => ({
			sn: sn.number, n: e.number, name: e.name, over: e.overview, still: e.still,
			f: e.file, air: e.air, runtime: e.runtime,
		}));
		out.push({ number: sn.number, name: sn.name, eps });
	}
	return out;
}

function renderWatchDetail() {
	const d = W.detail;
	if (!d) return;
	const t = d.title, det = d.detail || {};
	const f = watchPlayFile(t);
	const resuming = !!watchResume(t);
	const seasons = watchEpRows(d);
	const host = $("watchDetail");
	replace(host, el("div", { class: "wd-sheet" },
		el("button", { class: "wd-close", type: "button", "aria-label": "Close", onclick: closeWatchDetail }, "✕"),
		el("div", { class: "wd-hero" },
			el("div", { class: "wh-bg", style: det.backdrop ? `background-image:url(/api/mb/img?p=${encodeURIComponent(det.backdrop)}&s=w780)` : (t.poster ? `background-image:url(/api/mb/img?p=${encodeURIComponent(t.poster)}&s=w780)` : "") }),
			el("div", { class: "wh-fade" }),
			el("div", { class: "wd-head" },
				t.poster ? el("img", { class: "wd-poster", src: `/api/mb/img?p=${encodeURIComponent(t.poster)}&s=w342`, alt: "" }) : null,
				el("div", {},
					el("h1", {}, t.title || "(unnamed)"),
					el("div", { class: "wd-meta" }, wdMetaLine(t, det)),
					el("div", { class: "wd-meta" },
						t.kind === "show"
							? `${watchSeenCount(t)} of ${watchCount(t).total} episodes here watched`
							: `${bytes(t.localSize)} of ${bytes(t.size)} here`)))),
		el("div", { class: "wd-actions" },
			f ? el("button", { class: "wh-play", type: "button",
				onclick: () => openWatchPlayer(t, f) }, "▶ ", resuming ? "Resume" : "Play") : null,
			!t.localSize ? el("span", { class: "wd-meta" }, "Not on this PC — nothing to play here.") : null,
			el("button", { class: "wh-ghost", type: "button", onclick: () => watchFixMatchUI(t) }, "Fix match"),
			t.state ? el("button", { class: "wh-ghost", type: "button", onclick: () => watchForgetFlow(t) }, "Forget") : null,
			t.localSize ? el("button", { class: "wh-ghost", type: "button", onclick: () => watchDeleteFlow(t) },
				t.state === "done" ? "Delete from this PC" : "Mark done & free") : null),
		el("div", { class: "wd-body", id: "wdBody" },
			t.kind === "movie" ? watchMovieFiles(t) : seasons.map((sn) => watchSeasonBlock(t, sn)),
			el("div", { class: "wd-fix", id: "wdFix" }))));
}

function watchMovieFiles(t) {
	if (!(t.files || []).length) return el("p", { class: "wd-empty" }, "No files here.");
	return el("div", { class: "wd-season" },
		el("div", { class: "wd-season-head" }, el("h3", {}, "Files"),
			el("span", { class: "spacer" })),
		t.files.map((f) => watchEpRow(t, null, { n: 0, name: f.name, f })));
}

function watchSeasonBlock(t, sn) {
	return el("div", { class: "wd-season" },
		el("div", { class: "wd-season-head" },
			el("h3", {}, sn.name || `Season ${sn.number}`),
			sn.eps.some((e) => e.f && e.f.watched)
				? el("button", { class: "wd-mini", type: "button",
					onclick: () => watchSeasonSeen(t, sn.number, false) }, "Mark season unwatched")
				: el("button", { class: "wd-mini", type: "button",
					onclick: () => watchSeasonSeen(t, sn.number, true) }, "Mark season watched"),
			el("span", { class: "spacer" }),
			el("button", { class: "wd-mini danger", type: "button",
				onclick: () => watchDeleteFlow(t, sn.number) }, "Delete season")),
		sn.eps.length
			? sn.eps.map((e) => watchEpRow(t, sn.number, e))
			: el("p", { class: "wd-empty" }, "No episodes of this season are in the library."));
}

function watchEpRow(t, sn, e) {
	const f = e.f;
	const pct = f && f.dur > 0 && !f.watched && f.pos > 5000 ? Math.min(100, Math.round((f.pos / f.dur) * 100)) : 0;
	const here = f && f.disk;
	return el("div", { class: "wd-ep" },
		el("div", {
			class: "wd-still" + (here ? " shimmer" : ""), title: here ? "Play" : "Not on this PC",
			onclick: here ? () => openWatchPlayer(t, f) : null,
		},
			e.still ? (() => {
				const img = el("img", { loading: "lazy", alt: "", src: `/api/mb/img?p=${encodeURIComponent(e.still)}&s=w185` });
				img.addEventListener("load", () => img.parentElement && img.parentElement.classList.remove("shimmer"));
				img.addEventListener("error", () => img.remove());
				return img;
			})() : null,
			here ? el("div", { class: "wd-playicon" }, "▶") : null),
		el("div", { class: "wd-ep-main" },
			el("div", { class: "wd-ep-name" },
				e.n ? el("span", { class: "wd-num" }, `S${wPad(e.sn || 0)}E${wPad(e.n)}`) : null,
				e.name || "(unnamed episode)"),
			e.over ? el("div", { class: "wd-ep-over" }, e.over) : null,
			pct ? el("div", { class: "wd-ep-bar" }, el("i", { style: `width:${pct}%` })) : null,
			f && !here ? el("div", { class: "wd-ep-over" }, "In your backup, not on this PC") : null),
		el("div", { class: "wd-ep-side" },
			f && f.watched ? el("span", { class: "wd-check", title: "Watched" }, "✓") : null,
			wpBadge(f),
			f ? el("button", {
				class: "wd-mini", type: "button", title: f.watched ? "Mark unwatched" : "Mark watched",
				onclick: () => watchSetSeen(f.path, !f.watched),
			}, f.watched ? "Unwatch" : "Watched") : null,
			f && here ? el("button", { class: "wd-mini", type: "button", title: "Play",
				onclick: () => openWatchPlayer(t, f) }, "Play") : null,
			f && here ? el("button", { class: "wd-mini danger", type: "button", title: "Delete from this PC",
				onclick: () => watchDeleteFlow(t, null, f) }, "Delete") : null));
}

// ---- Fix match ----

function watchFixMatchUI(t) {
	const box = $("wdFix");
	if (!box) return;
	const input = el("input", { type: "search", placeholder: `Search TMDB for “${t.title}”…` });
	const results = el("div", { class: "wd-pick" });
	const go = async () => {
		const q = input.value.trim() || t.title;
		replace(results, el("span", { class: "wd-empty" }, "Searching…"));
		try {
			const d = await api("/api/mb/search?q=" + encodeURIComponent(q));
			replace(results, (d.items || []).slice(0, 12).map((it) => {
				const img = it.poster
					? el("img", { src: `/api/mb/img?p=${encodeURIComponent(it.poster)}&s=w185`, alt: "" })
					: el("div", { class: "shimmer", style: "width:92px;aspect-ratio:2/3;border-radius:6px" });
				return el("div", { class: "wp", onclick: () => watchFixMatchPick(t, it) }, img,
					`${it.title}${it.year ? ` (${it.year})` : ""}`);
			}), (d.items || []).length ? null : el("span", { class: "wd-empty" }, "Nothing found."));
		} catch (e) {
			replace(results, el("span", { class: "wd-empty" }, e.message));
		}
	};
	input.addEventListener("keydown", (ev) => { if (ev.key === "Enter") go().catch((e) => toast(e.message)); });
	replace(box,
		el("div", { class: "wd-season-head" }, el("h3", {}, "Fix match"),
			el("span", { class: "spacer" }),
			el("button", { class: "wd-mini", type: "button", onclick: () => replace(box) }, "Close")),
		el("p", { class: "wd-ep-over" }, "Wrong poster or info? Search TMDB and pick the right entry; the choice is remembered."),
		el("div", { class: "wd-fix-row" }, input,
			el("button", { class: "wd-mini", type: "button", onclick: () => go().catch((e) => toast(e.message)) }, "Search")),
		results);
	input.focus();
}

async function watchFixMatchPick(t, it) {
	try {
		await api("/api/watch/fixmatch", {
			folder: t.folder,
			kind: it.kind === "show" ? "tv" : "movie",
			id: it.id,
		});
		toast(`Matched “${t.title}” to ${it.title}.`);
		watchForgetDetailCache(t.folder);
		await loadWatched();
		await openWatchDetail(t.folder);
	} catch (e) {
		toast(e.message);
	}
}
// ---- actions ----

async function watchPlay(folder, path) {
	try {
		const r = await api("/api/watch/open", { folder, path, queue: true });
		const extra = r.queued ? ` (+${r.queued} queued after it)` : "";
		toast(`VLC: ${r.name}${extra}${r.startAt ? " — resumed" : ""}`);
		setTimeout(() => { loadWatched(); if (W.detailFolder) openWatchDetail(W.detailFolder); }, 3000);
	} catch (e) {
		toast(e.message);
	}
}

async function watchSetSeen(path, seen) {
	try {
		await api("/api/watch/seen", { path, seen });
		watchForgetDetailCache(W.detailFolder);
		await loadWatched();
		if (W.detailFolder) await openWatchDetail(W.detailFolder);
	} catch (e) {
		toast(e.message);
	}
}

async function watchSeasonSeen(t, season, seen) {
	try {
		await api("/api/watch/seen", { folder: t.folder, season, seen });
		watchForgetDetailCache(t.folder);
		await loadWatched();
		await openWatchDetail(t.folder);
	} catch (e) {
		toast(e.message);
	}
}

// watchResult shows what freeing did: what went, and what was kept and why.
function watchResult(r, what) {
	const freed = r.result && r.result.notes && r.result.notes.length ? r.result.notes.join(" ") : null;
	const kept = (r.result && r.result.kept && r.result.kept.length ? r.result.kept : null)
		|| (r.kept && r.kept.length ? r.kept : null);
	dialog({
		title: what,
		body: el("div", {},
			freed ? el("p", {}, freed) : el("p", {}, r.note || "Done. See Activity for progress."),
			kept ? [
				el("p", {}, "Kept on this PC, because it isn't safely backed up yet:"),
				el("ul", { class: "list" }, kept.map((k) => el("li", { class: "hint" }, k))),
			] : null),
		buttons: [{ label: "OK", value: true, primary: true }],
	});
}

// watchDeleteFlow confirms, marks done (which records it as watched even when
// nothing can be deleted) and frees what is verified. scope: null = the whole
// title, a number = one season, an object = one episode file.
async function watchDeleteFlow(t, season, file) {
	let what, body, req;
	if (file) {
		what = `Delete ${file.name} from this PC?`;
		body = el("p", {}, "Only deleted if your backup in Telegram still has a verified copy of it; otherwise it is kept and the tab says why. It counts as watched either way.");
		req = { folder: t.folder, episode: file.path };
	} else if (season) {
		what = `Delete Season ${season} of ${t.title} from this PC?`;
		body = el("p", {}, "Only what is verified in your Telegram backup is deleted; the rest is kept and the tab says why. The season counts as watched either way.");
		req = { folder: t.folder, season };
	} else {
		what = `Mark ${t.title} done?`;
		body = el("p", {}, "This deletes what is verified in your Telegram backup from this PC (", el("b", {}, bytes(t.localSize)), ") — anything not verified is kept and the tab says why. Your backup keeps everything, and you can restore it any time.");
		req = { folder: t.folder };
	}
	const go = await dialog({
		title: what, body,
		buttons: [{ label: "Keep it", value: null }, { label: "Yes, free the space", value: true, primary: true, danger: true }],
	});
	if (!go) return;
	try {
		const r = await api("/api/watch/done", req);
		watchForgetDetailCache(t.folder);
		await loadWatched();
		if (W.detailFolder) await openWatchDetail(W.detailFolder);
		watchResult(r, what.replace("?", " — done").replace("Delete ", "Deleted ").replace("Mark ", "Marked "));
	} catch (e) {
		toast(e.message);
	}
}

async function watchForgetFlow(t) {
	const go = await dialog({
		title: `Forget ${t.title}?`,
		body: el("p", {}, "Takes it off the watched list. No file is touched; watching it again starts fresh."),
		buttons: [{ label: "Keep it", value: null }, { label: "Forget", value: true, primary: true }],
	});
	if (!go) return;
	try {
		await api("/api/watch/forget", { folder: t.folder });
		watchForgetDetailCache(t.folder);
		closeWatchDetail();
		await loadWatched();
	} catch (e) {
		toast(e.message);
	}
}

async function watchFreeAll(paths, total) {
	const go = await dialog({
		title: `Free ${bytes(total)}?`,
		body: el("div", {},
			el("p", {}, "This deletes the local copies of everything below — and only where your Telegram backup still has a verified copy:"),
			el("ul", { class: "list" }, paths.map((p) => el("li", { class: "hint" }, p.what)))),
		buttons: [{ label: "Keep everything", value: null }, { label: `Free ${bytes(total)}`, value: true, primary: true, danger: true }],
	});
	if (!go) return;
	try {
		const r = await api("/api/watch/free", { paths: paths.map((p) => p.path) });
		await loadWatched();
		watchResult(r, "Ready to free up — done");
	} catch (e) {
		toast(e.message);
	}
}

// ---- keyboard and leaving the tab ----

document.addEventListener("keydown", (ev) => {
	if (ev.key === "Escape" && !WP.open && W.detailFolder) { closeWatchDetail(); }
});

document.addEventListener("click", (ev) => {
	const b = ev.target.closest(".tabs button");
	if (!b || !b.dataset.tab) return;
	if (b.dataset.tab !== "watched" && W.detailFolder) closeWatchDetail();
	if (b.dataset.tab === "watched") {
		try { W.restoreY = (JSON.parse(localStorage.getItem("tgvault.watch") || "{}")).y || 0; } catch { W.restoreY = 0; }
	}
});

if (location.hash === "#watched") {
	const open = () => { if (typeof tab !== "undefined") { showTab("watched"); } else { setTimeout(open, 50); } };
	open();
}

// ---- the in-page player (Video.js 10, vendored locally; HLS through its
// bundled hls.js engine) ----

// WP is the player's state. mode is "direct" (the browser decodes the file
// itself) or "hls" (the app streams it converted through HLS playlists built
// from ffprobe's true duration, so seeking is native). Files that can play
// in neither open in VLC instead.
const WP = { open: false, t: null, file: null, next: null, timer: null, key: null };
// wpPos remembers the live playback position of each file, fresher than the
// detail data the play button was rendered from.
const wpPos = {};

// wpBrowserCan is the runtime check: the server says what the file is, the
// browser says whether it can decode that combination.
function wpBrowserCan(codecs) {
	if (!codecs) return false;
	const [video, audio] = codecs.split("+");
	const vType = { "H.264": "avc1.640028", HEVC: "hvc1.1.6.L93.B0", AV1: "av01.0.05M.08", "VP9": "vp09.00.10.08" }[video];
	if (!vType) return false;
	const aType = { AAC: "mp4a.40.2", MP3: "mp3", FLAC: "flac", Opus: "opus" }[audio] || "";
	const codecsParam = aType ? `video/mp4; codecs="${vType},${aType}"` : `video/mp4; codecs="${vType}"`;
	const v = document.createElement("video");
	if (v.canPlayType(codecsParam)) return true;
	return !!v.canPlayType(`video/x-matroska; codecs="${vType}${aType ? "," + aType : ""}"`);
}

async function openWatchPlayer(t, f) {
	if (!f || !f.disk || f.play === "vlc" || !f.play) { watchPlay(t.folder, f && f.path); return; }
	WP.t = t;
	WP.file = f;
	if (wpPos[f.path] !== undefined) f = Object.assign({}, f, { pos: wpPos[f.path], dur: wpPos[f.path + ":dur"] || f.dur });
	WP.next = wpNextAfter(t, f.path);
	// the page decides the pipeline: direct when the browser can decode the
	// file, HLS (converted by the app) when it can't
	const pipeline = f.play === "direct" && wpBrowserCan(f.codecs) ? "direct" : "hls";
	let r;
	try {
		r = await api("/api/watch/playurl", { path: f.path, pipeline });
	} catch (e) {
		buildWatchPlayer(null, pipeline, 0);
		WP.open = true;
		wpActionBar();
		wpShowError(e.message);
		return;
	}
	if (!WP.file || WP.file.path !== f.path) return; // switched meanwhile
	WP.key = wpKeyOf(r.url);
	WP.open = true;
	wpActionBar();
	const res = watchResume(Object.assign({}, t, { files: t.files && t.files.map(x => x.path === f.path ? f : x),
		seasons: t.seasons && t.seasons.map(sn => ({ number: sn.number, state: sn.state,
			episodes: (sn.episodes || []).map(x => x.path === f.path ? f : x) })) }));
	buildWatchPlayer(r.url, r.pipeline || pipeline, res && res.path === f.path ? res.pos / 1000 : 0);
}

// wpNextAfter is the next unwatched episode that is here, in watching order.
function wpNextAfter(t, chosen) {
	const eps = [];
	for (const sn of t.seasons || []) for (const f of sn.episodes || []) eps.push(f);
	let past = false;
	for (const f of eps) {
		if (f.path === chosen) { past = true; continue; }
		if (past && f.disk && !f.watched) return f;
	}
	return null;
}

// wpKeyOf pulls the play key out of a playlist link, so closing the player
// can throw the cached segments away.
function wpKeyOf(url) {
	const m = String(url).match(/\/api\/watch\/hls\/([^/]+)\//);
	return m ? m[1] : null;
}

function buildWatchPlayer(url, pipeline, resumeSec) {
	const overlay = document.getElementById("wpOverlay");
	overlay.hidden = false;
	document.body.style.overflow = "hidden";
	const stage = overlay.querySelector(".wp-stage");
	// a fresh player each time: swapping sources across episodes and
	// pipelines stays predictable
	if (url) {
		const media = pipeline === "hls"
			? el("hlsjs-video", { src: url, playsinline: "" })
			: el("video", { src: url, playsinline: "" });
		// the media element sits inside the skin, per Video.js's layout
		replace(stage, el("video-player", { class: "wp-player" },
			el("video-skin", { style: "display:block;width:100%;aspect-ratio:16/9;" }, media)));
	} else {
		replace(stage, null);
	}
	if (!url) return;
	const media = stage.querySelector("video, hlsjs-video");
	media.addEventListener("error", () => {
		if (!WP.open || !media.currentSrc) return;
		wpShowError("the stream stopped - it can be retried");
	});
	// the real position, on the file's own timeline (the HLS playlist covers
	// the whole file), reported every few seconds; reaching the end marks
	// the episode watched without a click
	let last = 0;
	media.addEventListener("timeupdate", () => {
		if (media.currentTime - last < 8) return;
		last = media.currentTime;
		wpReportProgress(false);
	});
	media.addEventListener("pause", () => wpReportProgress(false));
	media.addEventListener("ended", () => {
		wpReportProgress(true);
		if (WP.next) { const n = WP.next; WP.next = wpNextAfter(WP.t, n.path); WP.file = n; openWatchPlayer(WP.t, n); }
		else wpClosePlayer();
	});
	media.addEventListener("loadedmetadata", () => {
		if (resumeSec > 0 && resumeSec < (media.duration || Infinity)) media.currentTime = resumeSec;
		wpReportProgress(false);
	});
	clearInterval(WP.timer);
	WP.timer = setInterval(() => { if (WP.open && WP.file) wpReportProgress(false); }, 10000);
}

// wpActionBar keeps the app-level buttons over the player up to date: the
// next episode when there is one, and Play in VLC always.
function wpActionBar() {
	const bar = document.getElementById("wpActions");
	if (!bar) return;
	const next = el("button", { id: "wpNext", class: "wp-act", type: "button", title: "Next episode",
		onclick: () => { if (WP.next) { const n = WP.next; WP.next = wpNextAfter(WP.t, n.path); WP.file = n; openWatchPlayer(WP.t, n); } } },
		"Next: " + (WP.next ? wpEpLabel(WP.next) : ""));
	next.hidden = !WP.next;
	const vlc = el("button", { id: "wpVLC", class: "wp-act", type: "button", title: "Play in VLC instead",
		onclick: () => { const t = WP.t, f = WP.file; wpClosePlayer(); watchPlay(t.folder, f.path); } }, "VLC");
	replace(bar, next, vlc);
}

function wpEpLabel(f) {
	const m = f.name.match(/S(\d{1,2})E(\d{1,3})/i);
	return m ? "S" + wPad(+m[1]) + "E" + wPad(+m[2]) : f.name.replace(/\.[^.]+$/, "");
}

function wpReportProgress(ended) {
	const media = document.querySelector("#wpOverlay video, #wpOverlay hlsjs-video");
	if (!media || !WP.file) return;
	const dur = Math.round((media.duration || 0) * 1000);
	const pos = Math.round(media.currentTime * 1000);
	if (dur <= 0) return;
	wpPos[WP.file.path] = ended ? 0 : pos;
	wpPos[WP.file.path + ":dur"] = dur;
	wpPos[WP.file.path + ":seen"] = ended;
	api("/api/watch/progress", { path: WP.file.path, pos: ended ? dur : pos, dur }).catch(() => {});
}

// wpShowError puts the problem inside the player, with ways out; it never
// closes the player or navigates away.
function wpShowError(message) {
	const stage = document.querySelector(".wp-stage");
	if (!stage) return;
	wpHideError();
	const box = el("div", { class: "wp-error" },
		el("p", {}, "Playback hit a problem: ", el("b", {}, message)),
		el("div", { class: "wp-error-actions" },
			el("button", { class: "wh-play", type: "button",
				onclick: () => { wpHideError(); openWatchPlayer(WP.t, WP.file); } }, "Retry"),
			el("button", { class: "wh-ghost", type: "button",
				onclick: () => { const t = WP.t, f = WP.file; wpClosePlayer(); watchPlay(t.folder, f.path); } }, "Play in VLC")));
	stage.appendChild(box);
}

function wpHideError() {
	const old = document.querySelector(".wp-error");
	if (old) old.remove();
}

// wpToggleFullscreen fullscreens the player container, so the custom action
// bar and overlays stay visible.
function wpToggleFullscreen() {
	if (document.fullscreenElement) { document.exitFullscreen().catch(() => {}); return; }
	const o = document.getElementById("wpOverlay");
	if (o) o.requestFullscreen().catch((e) => toast("Fullscreen: " + e.message));
}

function wpClosePlayer() {
	WP.open = false;
	clearInterval(WP.timer);
	const media = document.querySelector("#wpOverlay video, #wpOverlay hlsjs-video");
	if (media) { wpReportProgress(false); media.pause(); media.removeAttribute("src"); media.load(); }
	wpHideError();
	const overlay = document.getElementById("wpOverlay");
	if (overlay) { overlay.hidden = true; replace(overlay.querySelector(".wp-stage"), null); }
	document.body.style.overflow = "";
	if (WP.key) { const k = WP.key; WP.key = null; api("/api/watch/hls-stop", { key: k }).catch(() => {}); }
	if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
	loadWatched();
	if (W.detailFolder) openWatchDetail(W.detailFolder);
}

document.addEventListener("click", (ev) => {
	if (ev.target.closest && ev.target.closest("#wpClose")) wpClosePlayer();
});

// keyboard: the skin handles the in-player keys; these are the app-level
// ones (10-second skips, fullscreen, next episode, Esc)
document.addEventListener("keydown", (ev) => {
	if (!WP.open) return;
	const media = document.querySelector("#wpOverlay video, #wpOverlay hlsjs-video");
	if (!media) return;
	switch (ev.key) {
		case "Escape":
			ev.preventDefault();
			if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
			else wpClosePlayer();
			break;
		case "ArrowLeft": ev.preventDefault(); media.currentTime = Math.max(0, media.currentTime - 10); break;
		case "ArrowRight": ev.preventDefault(); media.currentTime = media.currentTime + 10; break;
		case "f": case "F": ev.preventDefault(); wpToggleFullscreen(); break;
		case "n": case "N": ev.preventDefault(); if (WP.next) { const n = WP.next; WP.next = wpNextAfter(WP.t, n.path); WP.file = n; openWatchPlayer(WP.t, n); } break;
	}
});

// how a file plays, as a badge on its row
function wpBadge(f) {
	if (!f || !f.disk || !f.play) return null;
	const what = f.play === "direct" ? ["Direct", "wbadge direct"]
		: f.play === "transcode" ? ["Transcoded", "wbadge trans"]
		: ["VLC", "wbadge vlc"];
	return el("span", { class: "wbadge " + what[1], title: what[0] === "Transcoded" ? "Converted while you watch" : what[0] }, what[0]);
}
