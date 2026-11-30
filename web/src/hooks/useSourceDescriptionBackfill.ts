import { useEffect, useRef, useState } from "react";
import type { Obj } from "@/types/common";
import { createBackfillRunGuard } from "./backfillRunGuard";

type Api = (path: string, opts?: RequestInit) => Promise<Obj>;

export type SourceDescriptionCounts = {
	artifact_pages?: number;
	file_pages?: number;
	artifacts_filled?: number;
	files_filled?: number;
	files_dated?: number;
	skipped_password?: number;
	skipped_manual_auth?: number;
	failures?: number;
};

const POLL_INTERVAL_MS = 2000;
// The server stops a run after 3 hours; keep polling a little longer so the
// final state of a run that ends right at that limit is still collected.
const POLL_WINDOW_MS = 3 * 60 * 60 * 1000 + 15 * 60 * 1000;

export type SourceDescriptionStatus = {
	status:
		| "idle"
		| "running"
		| "completed"
		| "failed"
		| "unknown"
		| "already_running";
	run_id?: string;
	target?: string;
	dry_run?: boolean;
	overwrite?: boolean;
	total?: number;
	processed?: number;
	current?: string;
	counts?: SourceDescriptionCounts;
	started_at?: string;
	finished_at?: string;
	elapsed_seconds?: number;
	error?: string;
	recent_errors?: string[];
};

export type SourceDescriptionTarget = "all" | "descriptions" | "uploaded_at";

function backfillLabel(target?: string): string {
	switch (target) {
		case "uploaded_at":
			return "投稿日時";
		case "descriptions":
			return "説明・コメント";
		default:
			return "説明・コメント・投稿日時";
	}
}

export function summarizeSourceDescriptionBackfill(
	status: SourceDescriptionStatus | null,
): string {
	if (!status) return "";
	const label = backfillLabel(status.target);
	if (status.status === "running") {
		const total = Number(status.total || 0);
		const processed = Number(status.processed || 0);
		const progress = total ? `${processed}/${total}` : `${processed}`;
		return `${label}を再取得中…（${progress}${status.current ? `・${status.current}` : ""}）`;
	}
	if (status.status === "failed") {
		return `${label}の再取得に失敗しました: ${status.error || "不明なエラー"}`;
	}
	const counts = status.counts || {};
	// The overwrite option only replaces descriptions; an uploaded_at run still
	// only fills blanks, so each item gets its own verb.
	const verb =
		status.overwrite && status.target !== "uploaded_at" ? "上書き" : "補完";
	const outcome = status.dry_run ? "します（プレビュー）" : "しました";
	const parts: string[] = [];
	if (counts.artifacts_filled)
		parts.push(`作品の説明 ${counts.artifacts_filled}件を${verb}${outcome}`);
	if (counts.files_filled)
		parts.push(
			`ファイルのコメント ${counts.files_filled}件を${verb}${outcome}`,
		);
	if (counts.files_dated)
		parts.push(`投稿日時 ${counts.files_dated}件を補完${outcome}`);
	const base =
		parts.length > 0
			? parts.join("・")
			: status.dry_run
				? `${verb}できる${label}はありませんでした（プレビュー）`
				: `新しく${verb}した${label}はありませんでした`;
	const extras: string[] = [];
	if (counts.skipped_password)
		extras.push(`パスワード要 ${counts.skipped_password}件`);
	if (counts.skipped_manual_auth)
		extras.push(`追加認証要 ${counts.skipped_manual_auth}件`);
	if (counts.failures) extras.push(`失敗 ${counts.failures}件`);
	return extras.length > 0 ? `${base}（${extras.join("・")}）` : base;
}

// useSourceDescriptionBackfill starts the uploader.jp description backfill and
// polls its progress. The job keeps running on the server when the screen is
// closed; a later visit shows the last result.
export function useSourceDescriptionBackfill(
	api: Api,
	notify: (message: string) => void,
	onFinished: () => void,
) {
	const [running, setRunning] = useState(false);
	const [status, setStatus] = useState<SourceDescriptionStatus | null>(null);
	const [note, setNote] = useState("");
	const timer = useRef<number | undefined>(undefined);
	const alive = useRef(true);
	// The guard ties every poll to the run that owns the screen. A start click
	// claims it before the POST resolves, so a late response from the previous
	// run cannot change the state while the new run is starting.
	const guard = useRef(createBackfillRunGuard()).current;
	// Refs keep the mount-time restore effect free of changing dependencies.
	const apiRef = useRef(api);
	apiRef.current = api;
	const pollRef = useRef<
		(runId: string, deadline: number, generation: number) => Promise<void>
	>(async () => {});

	const poll = async (runId: string, deadline: number, gen: number) => {
		const controller = new AbortController();
		const requestTimeout = window.setTimeout(() => controller.abort(), 10_000);
		try {
			const path = runId
				? `/admin/source-descriptions/backfill?run_id=${encodeURIComponent(runId)}`
				: "/admin/source-descriptions/backfill";
			const next = (await api(path, {
				signal: controller.signal,
			})) as SourceDescriptionStatus;
			window.clearTimeout(requestTimeout);
			if (!alive.current || !guard.accepts(runId, gen)) return;
			if (next.status === "unknown") {
				// The server no longer knows this run (for example after a restart).
				// Stop polling instead of waiting for the deadline.
				setRunning(false);
				setNote(
					"実行結果を確認できませんでした（サーバーの再起動などで状態が失われた可能性があります）",
				);
				notify("再取得の実行結果を確認できませんでした");
				onFinished();
				return;
			}
			if (next.run_id === runId) {
				setStatus(next);
				if (
					next.status === "completed" ||
					next.status === "failed" ||
					next.status === "idle"
				) {
					setRunning(false);
					notify(summarizeSourceDescriptionBackfill(next));
					onFinished();
					return;
				}
			}
		} catch (error) {
			window.clearTimeout(requestTimeout);
			if (!alive.current || !guard.accepts(runId, gen)) return;
			setRunning(false);
			setNote("結果未確認（サーバー側では継続している可能性があります）");
			notify(
				error instanceof Error ? error.message : "状態を取得できませんでした",
			);
			return;
		}
		if (!alive.current || !guard.accepts(runId, gen)) return;
		if (Date.now() > deadline) {
			setRunning(false);
			setNote("結果未確認（サーバー側では継続している可能性があります）");
			notify(
				"再取得の完了を確認できませんでした。時間をおいて再度確認してください。",
			);
			return;
		}
		timer.current = window.setTimeout(
			() => poll(runId, deadline, gen),
			POLL_INTERVAL_MS,
		);
	};
	pollRef.current = poll;

	// The run guard is a stable ref; adding its methods as dependencies would
	// re-run the restore on every render.
	// biome-ignore lint/correctness/useExhaustiveDependencies: guard is a stable ref
	useEffect(() => {
		alive.current = true;
		// Restore the server-side state so a reload neither hides a running job nor
		// makes the screen offer a duplicate start.
		const restore = async () => {
			const controller = new AbortController();
			const requestTimeout = window.setTimeout(
				() => controller.abort(),
				10_000,
			);
			try {
				const current = (await apiRef.current(
					"/admin/source-descriptions/backfill",
					{ signal: controller.signal },
				)) as SourceDescriptionStatus;
				window.clearTimeout(requestTimeout);
				// A start click or a newer restore already owns the screen.
				if (!alive.current || !guard.restoreAllowed()) {
					return;
				}
				if (current.status === "running" && current.run_id) {
					const gen = guard.generation();
					guard.adopt(current.run_id, gen);
					setStatus(current);
					setRunning(true);
					pollRef.current(current.run_id, Date.now() + POLL_WINDOW_MS, gen);
				} else if (
					current.status === "completed" ||
					current.status === "failed"
				) {
					setStatus(current);
				}
			} catch {
				window.clearTimeout(requestTimeout);
				// The operation stays usable even when the initial state is unknown.
			}
		};
		restore();
		return () => {
			alive.current = false;
			window.clearTimeout(timer.current);
		};
	}, []);

	const start = async (options?: {
		dryRun?: boolean;
		overwrite?: boolean;
		target?: SourceDescriptionTarget;
	}) => {
		if (running) return;
		const label = backfillLabel(options?.target);
		// Overwrite never applies to the upload date. Do not send it for an
		// uploaded_at-only run, even when the checkbox was left on.
		const overwrite =
			Boolean(options?.overwrite) && options?.target !== "uploaded_at";
		// Claim the screen immediately: monitors and restore responses that land
		// after this click, including while the POST is in flight, are ignored.
		// The generation also separates two monitors that share a run id.
		const gen = guard.beginStart();
		window.clearTimeout(timer.current);
		setRunning(true);
		setStatus(null);
		setNote("");
		try {
			const controller = new AbortController();
			const requestTimeout = window.setTimeout(
				() => controller.abort(),
				10_000,
			);
			const response = await api("/admin/source-descriptions/backfill", {
				method: "POST",
				signal: controller.signal,
				body: JSON.stringify({
					dry_run: Boolean(options?.dryRun),
					overwrite,
					target: options?.target ?? "all",
				}),
			});
			window.clearTimeout(requestTimeout);
			if (!alive.current) return;
			const runId = typeof response.run_id === "string" ? response.run_id : "";
			if (!runId) {
				setRunning(false);
				setNote("結果未確認（実行IDを取得できませんでした）");
				notify(`${label}の実行IDを取得できませんでした`);
				return;
			}
			if (response.status === "already_running") {
				// Report the target of the run that is actually running, not the
				// target this screen requested.
				const target = response.target;
				const runningLabel =
					target === "uploaded_at" ||
					target === "descriptions" ||
					target === "all"
						? backfillLabel(target)
						: "";
				notify(
					runningLabel
						? `${runningLabel}の再取得は実行中です（完了を待機します）`
						: "再取得は実行中です（完了を待機します）",
				);
			} else {
				const scope =
					options?.target === "descriptions" ? label : "説明・コメント";
				const dates =
					options?.target === "descriptions" ? "" : "（投稿日時は空欄を補完）";
				notify(
					options?.dryRun
						? overwrite
							? `${scope}を既存の値も含めて上書きするプレビューを実行します（書き込みなし）${dates}`
							: `${label}の再取得をプレビューします（書き込みなし）`
						: overwrite
							? `${scope}を既存の値も含めて上書きします${dates}`
							: `${label}の再取得を開始しました`,
				);
			}
			guard.adopt(runId, gen);
			poll(runId, Date.now() + POLL_WINDOW_MS, gen);
		} catch (error) {
			if (!alive.current) return;
			setRunning(false);
			notify(
				error instanceof Error
					? error.message
					: `${label}を開始できませんでした`,
			);
		}
	};

	return {
		start,
		running,
		status,
		summary: note || summarizeSourceDescriptionBackfill(status),
	};
}
