import {
	Check,
	Copy,
	ExternalLink,
	Eye,
	EyeOff,
	Files,
	KeyRound,
	Pencil,
	SaveCheck,
} from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useNavigate, useParams } from "react-router-dom";
import { downloadRequestIntakeFile } from "@/api/admin";
import { saveCatalogFileContent } from "@/api/download";
import { Heading } from "@/components/common/Heading";
import { Status } from "@/components/common/Status";
import { useData } from "@/hooks/useData";
import { bytes, date } from "@/lib/format";
import type { Obj } from "@/types/common";
import { includeSelectedAuthor } from "./authorSelection.js";
import { ConversationLinks } from "./ConversationLinks";
import { ReviewAssist } from "./ReviewAssist";

type ApiClient = (path: string, options?: RequestInit) => Promise<Obj>;

type RequestDetailPageProps = {
	api: ApiClient;
	refresh: number;
	notify: (message: string) => void;
	role: string;
	bumpRefresh?: () => void;
};

async function fetchAllArtifactFiles(
	api: ApiClient,
	aid: string,
): Promise<Obj[]> {
	// all=true returns the artifact's files in one query, avoiding offset
	// pagination drift and duplicate/missing rows while files are being added.
	const result = await api(
		`/catalog/files?artifact_id=${encodeURIComponent(aid)}&all=true`,
	);
	return (result.items || []) as Obj[];
}

// UTF-16コード単位で切り詰め、末尾が上位サロゲート（0xD800–0xDBFF）にならないよう調整する。
// 1文字が2コード単位を占めるサロゲートペアを分断しない。
function safeSlice(str: string, max: number): string {
	if (str.length <= max) return str;
	let result = str.slice(0, max);
	const lastCode = result.charCodeAt(result.length - 1);
	if (lastCode >= 0xd800 && lastCode <= 0xdbff) {
		result = result.slice(0, -1);
	}
	return result;
}

export function RequestDetailPage({
	api,
	refresh,
	notify,
	role,
	bumpRefresh,
}: RequestDetailPageProps) {
	const { id = "" } = useParams();
	const nav = useNavigate();
	const [localRefresh, setLocalRefresh] = useState(0);

	const [filesPage, setFilesPage] = useState(1);
	const [filesTotal, setFilesTotal] = useState(0);
	const filesLimit = 20;
	const filesTotalPages = Math.max(1, Math.ceil(filesTotal / filesLimit));

	// 基本データの取得
	const requestData = useData(
		api,
		`/moderation/public-requests/${encodeURIComponent(id)}`,
		refresh + localRefresh,
	);
	const request: Obj | undefined = requestData.data.item;
	const artifactID = String(request?.artifact_id || "");

	// ファイルデータの取得
	const [files, setFiles] = useState<Obj[]>([]);
	const [filesLoading, setFilesLoading] = useState(false);
	const [filesError, setFilesError] = useState("");

	// アシストの進捗判定は表示ページではなく全関連ファイルで行う。
	const [assistFiles, setAssistFiles] = useState<Obj[]>([]);
	const [assistFilesLoading, setAssistFilesLoading] = useState(false);
	const [assistFilesError, setAssistFilesError] = useState("");

	// biome-ignore lint/correctness/useExhaustiveDependencies: refresh/localRefresh は全件を再集計するための意図的な依存
	useEffect(() => {
		if (!artifactID) {
			setAssistFiles([]);
			setAssistFilesError("");
			setAssistFilesLoading(false);
			return;
		}
		let cancelled = false;
		setAssistFilesLoading(true);
		setAssistFilesError("");
		fetchAllArtifactFiles(api, artifactID)
			.then((all) => {
				if (!cancelled) setAssistFiles(all);
			})
			.catch((e: Error) => {
				if (!cancelled) setAssistFilesError(e.message);
			})
			.finally(() => {
				if (!cancelled) setAssistFilesLoading(false);
			});
		return () => {
			cancelled = true;
		};
	}, [api, artifactID, refresh, localRefresh]);

	// biome-ignore lint/correctness/useExhaustiveDependencies: refresh/localRefresh は再取得のトリガー、linked_file_name は申請切替の検知用
	useEffect(() => {
		let cancelled = false;

		async function loadFiles() {
			setFiles([]);
			setFilesTotal(0);
			setFilesError("");

			if (!artifactID && !request?.file_object_id) {
				setFilesLoading(false);
				return;
			}

			setFilesLoading(true);

			try {
				let loadedFiles: Obj[];
				let total: number;
				const result = await api(
					`/catalog/files?artifact_id=${encodeURIComponent(artifactID)}&page=${filesPage}&limit=${filesLimit}`,
				);

				loadedFiles = result.items || [];
				total = Number(result.total || 0);

				if (!cancelled) {
					setFiles(loadedFiles);
					setFilesTotal(total);
					if (loadedFiles.length === 0 && total > 0) {
						const lastPage = Math.max(1, Math.ceil(total / filesLimit));
						if (filesPage !== lastPage) {
							setFilesPage(lastPage);
						}
					}
				}
			} catch (e) {
				if (!cancelled) {
					setFilesError((e as Error).message);
				}
			} finally {
				if (!cancelled) {
					setFilesLoading(false);
				}
			}
		}

		void loadFiles();

		return () => {
			cancelled = true;
		};
	}, [
		api,
		artifactID,
		request?.file_object_id,
		request?.linked_file_name,
		filesPage,
		refresh,
		localRefresh,
	]);

	// biome-ignore lint/correctness/useExhaustiveDependencies: 対象の作品・ファイルが変わったらページを先頭へ戻す
	useEffect(() => {
		setFilesPage(1);
	}, [artifactID, request?.file_object_id, request?.linked_file_name]);

	const [status, setStatus] = useState("in_review");
	const [authorMode, setAuthorMode] = useState<"existing" | "create">(
		"existing",
	);
	const [authorUserID, setAuthorUserID] = useState("");
	const [authorEmail, setAuthorEmail] = useState("");
	const [authors, setAuthors] = useState<Obj[]>([]);
	const [selectedAuthor, setSelectedAuthor] = useState<Obj | null>(null);
	const authorOptions = includeSelectedAuthor(authors, selectedAuthor);
	const [authorsPage, setAuthorsPage] = useState(1);
	const [authorsHasMore, setAuthorsHasMore] = useState(false);
	const [authorsLoadingMore, setAuthorsLoadingMore] = useState(false);
	const [createdCredentialsByRequestID, setCreatedCredentialsByRequestID] =
		useState<Record<string, { email: string; password: string }>>({});
	const createdCredentials = request
		? createdCredentialsByRequestID[request.id]
		: undefined;
	const [showCreatedPassword, setShowCreatedPassword] = useState(false);
	const [copiedCredentialField, setCopiedCredentialField] = useState("");
	const [reason, setReason] = useState("");
	const [saving, setSaving] = useState(false);
	const [password, setPassword] = useState("");
	const [activeArtifactID, setActiveArtifactID] = useState("");
	const [terms, setTerms] = useState(false);
	const [preserving, setPreserving] = useState(false);
	const [preserveMessage, setPreserveMessage] = useState("");
	const [downloadingFileID, setDownloadingFileID] = useState("");
	const [intakeIngesting, setIntakeIngesting] = useState(false);
	const [intakeIngestMessage, setIntakeIngestMessage] = useState("");
	const [misskeyTag, setMisskeyTag] = useState("");
	const [misskeyDistributor, setMisskeyDistributor] = useState("");
	const [misskeyGenre, setMisskeyGenre] = useState("");
	const [misskeyUploader, setMisskeyUploader] = useState("");
	const [misskeyBusy, setMisskeyBusy] = useState(false);
	const [misskeyMessage, setMisskeyMessage] = useState("");
	const [misskeyPosted, setMisskeyPosted] = useState(false);
	const [misskeyError, setMisskeyError] = useState("");
	const [_misskeyResultRequestId, setMisskeyResultRequestId] = useState("");
	const currentMisskeyRequestIdRef = useRef<string>("");
	const postCounterRef = useRef(0);
	const [candidates, setCandidates] = useState<Obj[]>([]);
	const [selectedURLs, setSelectedURLs] = useState<string[]>([]);
	const [isTitleEditing, setIsTitleEditing] = useState<boolean>(false);
	const [title, setTitle] = useState<string>("タイトル未入力の申請");
	// biome-ignore lint/correctness/useExhaustiveDependencies: 申請の id/status が変わったときだけ対応状態を同期する
	useEffect(() => {
		if (request) {
			setStatus(request.status === "pending" ? "in_review" : request.status);
			setReason("");
		}
	}, [request?.id, request?.status]);
	// biome-ignore lint/correctness/useExhaustiveDependencies: 別の申請を開いたら author 入力を初期化する
	useEffect(() => {
		setAuthorMode("existing");
		setAuthorUserID("");
		setSelectedAuthor(null);
		setAuthorEmail("");
	}, [request?.id]);
	// biome-ignore lint/correctness/useExhaustiveDependencies: 申請が変わったらタイトルを同期する
	useEffect(() => {
		setTitle(request?.title || "");
	}, [request?.id, request?.title]);
	// biome-ignore lint/correctness/useExhaustiveDependencies: 別の申請を開いたら Misskey 投稿フォームを初期化する
	useEffect(() => {
		setMisskeyTag("");
		setMisskeyDistributor(safeSlice(String(request?.creator_name || ""), 120));
		setMisskeyGenre("");
		setMisskeyUploader(
			safeSlice(
				String(
					request?.title ||
						request?.linked_artifact_title ||
						request?.linked_file_name ||
						"",
				),
				120,
			),
		);
		setMisskeyMessage("");
		setMisskeyPosted(false);
		setMisskeyResultRequestId("");
		currentMisskeyRequestIdRef.current = "";
		setMisskeyBusy(false);
		setMisskeyError("");
	}, [request?.id]);
	// biome-ignore lint/correctness/useExhaustiveDependencies: 申請が変わったときだけ author 候補を読み直す
	useEffect(() => {
		if (request?.request_type !== "preservation") return;
		let cancelled = false;
		setAuthors([]);
		setAuthorsPage(1);
		setAuthorsHasMore(false);
		api("/moderation/authors?page=1")
			.then((result: Obj) => {
				if (cancelled) return;
				const items: Obj[] = result.items || [];
				setAuthors(items);
				setAuthorsPage(Number(result.page) || 1);
				setAuthorsHasMore(Boolean(result.has_more));
				if (items.length) {
					setAuthorUserID((prev) => prev || String(items[0].id));
					setSelectedAuthor((prev) => prev || items[0]);
				}
			})
			.catch((e: Error) => notify(e.message));
		return () => {
			cancelled = true;
		};
	}, [api, notify, request?.id, request?.request_type]);

	async function loadMoreAuthors() {
		if (authorsLoadingMore || !authorsHasMore) return;
		setAuthorsLoadingMore(true);
		try {
			const nextPage = authorsPage + 1;
			const result: Obj = await api(`/moderation/authors?page=${nextPage}`);
			const items: Obj[] = result.items || [];
			setAuthors((current) => [...current, ...items]);
			setAuthorsPage(Number(result.page) || nextPage);
			setAuthorsHasMore(Boolean(result.has_more));
		} catch (e) {
			notify((e as Error).message);
		} finally {
			setAuthorsLoadingMore(false);
		}
	}

	async function downloadRelatedFile(file: Obj) {
		if (downloadingFileID) return;
		setDownloadingFileID(String(file.id));
		let message = "";
		try {
			await saveCatalogFileContent(
				{ id: String(file.id), original_filename: file.original_filename },
				(next) => {
					message = next;
				},
			);
			notify(message || "ファイルを保存しました");
		} catch (e) {
			notify(message || (e as Error).message);
		} finally {
			setDownloadingFileID("");
		}
	}

	async function ingestAcceptedUpload() {
		if (!request) return;
		if (
			!window.confirm(
				"権利者の再配布許諾と配布条件を確認済みですか？ この操作はファイルを保存ノードへ保全しますが、一般公開は有効化しません。",
			)
		)
			return;
		setIntakeIngesting(true);
		setIntakeIngestMessage("保全タスクを登録しています…");
		try {
			const result = await api(
				`/moderation/public-requests/${request.id}/ingest-upload`,
				{
					method: "POST",
				},
			);
			setIntakeIngestMessage(
				`保全タスクを登録しました。ファイルID: ${result.file_object_id || "登録済み"}。公開設定は別途確認してください。`,
			);
			notify("カタログ登録と保全タスクの登録が完了しました");
			setLocalRefresh((x) => x + 1);
			bumpRefresh?.();
		} catch (e) {
			setIntakeIngestMessage(`登録できませんでした：${(e as Error).message}`);
			notify((e as Error).message);
		} finally {
			setIntakeIngesting(false);
		}
	}
	async function saveStatus() {
		if (!request || reason.trim().length < 3) {
			notify("対応理由を3文字以上で入力してください");
			return;
		}
		if (
			request.request_type === "deletion" &&
			status === "accepted" &&
			role !== "admin"
		) {
			notify("削除申請の承認は管理者のみです");
			return;
		}
		if (
			request.request_type === "deletion" &&
			status === "accepted" &&
			!window.confirm(
				"削除申請を承認すると、公開停止に加えて保存ノードへの削除タスクが登録されます。対象を確認しましたか？",
			)
		)
			return;
		const assigningAuthor =
			request.status !== "accepted" &&
			!request.author_assigned &&
			request.request_type === "preservation" &&
			status === "accepted";
		if (assigningAuthor) {
			if (authorMode === "existing" && !authorUserID) {
				notify("紐付けるauthorを選択してください");
				return;
			}
			if (
				authorMode === "create" &&
				!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(authorEmail.trim())
			) {
				notify("有効なメールアドレスを入力してください");
				return;
			}
		}
		const requestID = request.id;
		const submittedAuthorEmail = authorEmail.trim();
		setSaving(true);
		try {
			const result = await api(`/moderation/public-requests/${requestID}`, {
				method: "PATCH",
				body: JSON.stringify({
					status,
					reason: reason.trim(),
					...(assigningAuthor
						? {
								author_mode: authorMode,
								...(authorMode === "existing"
									? { author_user_id: authorUserID }
									: { author_email: authorEmail.trim() }),
							}
						: {}),
				}),
			});
			if (result.initial_password) {
				setShowCreatedPassword(false);
				setCopiedCredentialField("");
				setCreatedCredentialsByRequestID((current) => ({
					...current,
					[requestID]: {
						email: submittedAuthorEmail,
						password: result.initial_password,
					},
				}));
			}
			notify("申請ステータスを更新しました");
			setReason("");
			setLocalRefresh((x) => x + 1);
			bumpRefresh?.();
		} catch (e) {
			notify((e as Error).message);
		} finally {
			setSaving(false);
		}
	}
	async function postToMisskey() {
		if (!request) return;
		if (
			!misskeyDistributor.trim() ||
			!misskeyGenre.trim() ||
			!misskeyUploader.trim()
		) {
			setMisskeyError(
				"配布者名・ジャンル・アップローダー名を入力してください。",
			);
			return;
		}
		const thisPostId = `${request.id}-${++postCounterRef.current}`;
		setMisskeyBusy(true);
		setMisskeyError("");
		setMisskeyMessage("");
		setMisskeyPosted(false);
		setMisskeyResultRequestId(thisPostId);
		currentMisskeyRequestIdRef.current = thisPostId;
		try {
			const result = await api(
				`/moderation/public-requests/${request.id}/misskey-post`,
				{
					method: "POST",
					body: JSON.stringify({
						distributor_name: misskeyDistributor.trim(),
						genre: misskeyGenre.trim(),
						uploader_name: misskeyUploader.trim(),
						tag: misskeyTag.trim(),
					}),
				},
			);
			if (currentMisskeyRequestIdRef.current === thisPostId) {
				setMisskeyMessage(result.note_url || "");
				setMisskeyPosted(true);
				notify("Misskey に投稿しました");
			}
		} catch (e) {
			if (currentMisskeyRequestIdRef.current === thisPostId) {
				setMisskeyError((e as Error).message);
			}
		} finally {
			if (currentMisskeyRequestIdRef.current === thisPostId) {
				setMisskeyBusy(false);
			}
		}
	}
	async function copyCredential(value: string, field: string) {
		try {
			await navigator.clipboard.writeText(value);
			setCopiedCredentialField(field);
			window.setTimeout(() => {
				setCopiedCredentialField((current) =>
					current === field ? "" : current,
				);
			}, 1600);
		} catch {
			notify("クリップボードにコピーできませんでした");
		}
	}
	async function ensureArtifact(req: Obj) {
		if (req.artifact_id) {
			setActiveArtifactID(String(req.artifact_id));
			return String(req.artifact_id);
		}
		const artifact: Obj = await api("/catalog/artifacts", {
			method: "POST",
			body: JSON.stringify({
				title: req.title || "保全リクエスト",
				creator_name: req.creator_name || undefined,
				source_url: req.source_url,
			}),
		});
		await api(`/moderation/public-requests/${req.id}`, {
			method: "PATCH",
			body: JSON.stringify({
				status: req.status === "pending" ? undefined : req.status,
				reason: "申請詳細ページから作品情報を登録",
				artifact_id: artifact.id,
			}),
		});
		setActiveArtifactID(String(artifact.id));
		setLocalRefresh((x) => x + 1);
		bumpRefresh?.();
		return String(artifact.id);
	}
	function individualURL(raw: string) {
		try {
			const u = new URL(raw);
			return (
				u.pathname.toLowerCase().includes("/download/") ||
				(u.hostname.toLowerCase().startsWith("dl") &&
					u.hostname.toLowerCase().includes("getuploader.com") &&
					u.pathname.toLowerCase().includes("/g/"))
			);
		} catch {
			return false;
		}
	}
	async function beginPreservation() {
		if (!request?.source_url || !terms) return;
		setPreserving(true);
		setPreserveMessage("保全対象を準備しています…");
		setCandidates([]);
		setSelectedURLs([]);
		try {
			const aid = await ensureArtifact(request);
			if (individualURL(request.source_url)) {
				let file: Obj | undefined;
				if (request.file_object_id) {
					try {
						const result = await api(
							`/catalog/files/${encodeURIComponent(String(request.file_object_id))}`,
						);
						file = result.file;
					} catch {
						// 直接取得できない場合は、作品内の全ファイルから検索する。
					}
				}
				if (!file) {
					const current = await fetchAllArtifactFiles(api, aid);
					file = current.find((x: Obj) => x.source_url === request.source_url);
				}

				if (file?.preservation_status === "verified") {
					setPreserveMessage(
						"このファイルはすでに検証済みです。重複取得を行いません。",
					);
					return;
				}
				if (!file) {
					file = await api(`/catalog/artifacts/${aid}/files`, {
						method: "POST",
						body: JSON.stringify({
							original_filename: (request.title || "取得待ち").slice(0, 500),
							size_bytes: 0,
							media_type: "application/octet-stream",
							source_url: request.source_url,
							redistribution_policy: "unchecked",
						}),
					});
				}
				if (!file) throw new Error("ファイル登録結果を取得できませんでした");
				await api(`/moderation/public-requests/${request.id}`, {
					method: "PATCH",
					body: JSON.stringify({
						reason: "保全対象ファイルを登録",
						artifact_id: aid,
						file_object_id: file.id,
					}),
				});
				const result = await api(`/catalog/files/${file.id}/ingest-source`, {
					method: "POST",
					body: JSON.stringify({
						source_url: request.source_url,
						accept_terms: true,
						priority: 3,
						password,
						public_request_id: request.id,
					}),
				});
				setPreserveMessage(
					result.source_fetch_task
						? `取得タスクを ${result.source_fetch_task.node_name || "取得ノード"} に登録しました。取得成功後に保存タスクが作成されます。`
						: result.message || "取得タスクを登録しました。",
				);
				setLocalRefresh((x) => x + 1);
				bumpRefresh?.();
			} else {
				const result = await api(
					`/catalog/artifacts/${aid}/discover-source-files`,
					{
						method: "POST",
						body: JSON.stringify({
							listing_url: request.source_url,
							accept_terms: true,
							password,
							public_request_id: request.id,
						}),
					},
				);
				const found: Obj[] = result.items || [];
				setCandidates(found);
				setSelectedURLs(found.map((x: Obj) => x.url));
				setPreserveMessage(
					`${result.pages_scanned ?? 0} ページを調査し、${found.length} 件のファイル候補を見つけました。取得するものを選択してください。`,
				);
			}
		} catch (e) {
			setPreserveMessage(`処理に失敗しました：${(e as Error).message}`);
		} finally {
			setPreserving(false);
		}
	}
	async function queueSelected() {
		const aid = activeArtifactID || String(request?.artifact_id || "");
		if (!request || !aid || !selectedURLs.length) return;
		setPreserving(true);
		let queued = 0,
			skipped = 0;
		const errors: string[] = [];
		try {
			const existing = await fetchAllArtifactFiles(api, aid);
			let linked = String(request.file_object_id || "");
			for (const item of candidates.filter((x: Obj) =>
				selectedURLs.includes(x.url),
			)) {
				try {
					let file: Obj | undefined = existing.find(
						(x: Obj) => x.source_url === item.url,
					);
					if (file?.preservation_status === "verified") {
						skipped++;
						continue;
					}
					if (!file) {
						const created: Obj = await api(`/catalog/artifacts/${aid}/files`, {
							method: "POST",
							body: JSON.stringify({
								original_filename: (item.label || "取得待ち").slice(0, 500),
								size_bytes: 0,
								media_type: "application/octet-stream",
								source_url: item.url,
								redistribution_policy: "unchecked",
							}),
						});
						file = created;
						existing.push(created);
					}
					if (!file?.id) throw new Error("ファイル登録結果にIDがありません");
					if (!linked) {
						await api(`/moderation/public-requests/${request.id}`, {
							method: "PATCH",
							body: JSON.stringify({
								reason: "保全対象ファイルを登録",
								artifact_id: aid,
								file_object_id: file.id,
							}),
						});
						linked = file.id;
					}
					const result = await api(`/catalog/files/${file.id}/ingest-source`, {
						method: "POST",
						body: JSON.stringify({
							source_url: item.url,
							accept_terms: true,
							priority: 3,
							password,
							public_request_id: request.id,
						}),
					});
					if (result.source_fetch_task) queued++;
				} catch (e) {
					errors.push(`${item.label || item.url}: ${(e as Error).message}`);
				}
			}
			setPreserveMessage(
				`取得タスク ${queued} 件登録、検証済みスキップ ${skipped} 件、失敗 ${errors.length} 件${errors.length ? `。最初の失敗：${errors[0]}` : ""}`,
			);
			setCandidates([]);
			setSelectedURLs([]);
			setActiveArtifactID("");
			setLocalRefresh((x) => x + 1);
			bumpRefresh?.();
		} catch (e) {
			setPreserveMessage(`処理に失敗しました：${(e as Error).message}`);
		} finally {
			setPreserving(false);
		}
	}
	async function saveTitle(value: string) {
		if (!request) {
			notify("内部エラー");
			return;
		}
		setSaving(true);
		try {
			await api(`/moderation/public-requests/${request.id}`, {
				method: "PATCH",
				body: JSON.stringify({
					title: value,
					reason: "アップローダー名の修正",
				}),
			});
			notify("タイトルを更新しました");
			setLocalRefresh((x) => x + 1);
			bumpRefresh?.();
			setIsTitleEditing(false);
		} catch (e) {
			notify((e as Error).message);
		} finally {
			setSaving(false);
		}
	}
	if (requestData.loading)
		return (
			<>
				<Heading
					eyebrow="申請詳細"
					title="申請を読み込んでいます"
					desc="申請情報を取得しています。"
				/>
				<div className="panel empty">読み込み中…</div>
			</>
		);
	if (requestData.error || !request)
		return (
			<Heading
				eyebrow="申請詳細"
				title="申請が見つかりません"
				desc={
					requestData.error ||
					"一覧から削除されたか、表示権限がない可能性があります。"
				}
				actions={
					<button
						type="button"
						className="secondary"
						onClick={() => nav("/admin/requests")}
					>
						申請一覧へ戻る
					</button>
				}
			/>
		);
	return (
		<div className="request-page">
			<div className="request-page-top">
				<button
					type="button"
					className="back-link"
					onClick={() => nav("/admin/requests")}
				>
					← 申請一覧に戻る
				</button>
				<span className="type-pill">
					{request.request_type === "preservation"
						? "保全"
						: request.request_type === "deletion"
							? "削除"
							: request.request_type === "takedown"
								? "公開停止"
								: request.request_type === "redistribution_assistance"
									? "再配布相談"
									: request.request_type === "publisher_assistance"
										? "配布代行"
										: "移設先情報"}
				</span>
				<Status value={request.status} />
			</div>
			<Heading
				eyebrow="申請詳細"
				title={
					<div
						style={{
							display: "flex",
							flexDirection: "row",
							justifyContent: "flex-start",
							alignItems: "center",
							gap: "4px",
						}}
					>
						{isTitleEditing ? (
							<input
								maxLength={500}
								value={title}
								onChange={(v) => setTitle(v.target.value)}
								placeholder="アップローダー・ファイル名"
								aria-label="申請のタイトル(アップローダー・ファイル名)"
							/>
						) : (
							title ||
							request.linked_file_name ||
							request.linked_artifact_title ||
							"タイトル未入力の申請"
						)}
						<button
							type="button"
							aria-label={isTitleEditing ? "タイトルを保存" : "タイトルを編集"}
							className="small-btn"
							disabled={saving}
							onClick={() => {
								if (isTitleEditing) {
									saveTitle(title);
								} else {
									setIsTitleEditing(true);
								}
							}}
						>
							{isTitleEditing ? <SaveCheck size={12} /> : <Pencil size={12} />}
						</button>
					</div>
				}
				desc={`受付日時：${date(request.created_at)}　／　申請ID：${request.id}`}
			/>
			{request.request_type === "preservation" &&
				(role === "admin" || role === "reviewer") && (
					<ReviewAssist
						request={request}
						allFiles={assistFiles}
						filesLoading={assistFilesLoading}
						filesError={assistFilesError}
						role={role}
						artifactID={artifactID}
						navigate={nav}
					/>
				)}
			<div className="request-page-grid">
				<div className="request-page-main">
					<section className="panel request-info-panel">
						<div className="panel-head">
							<div>
								<h2>申請内容</h2>
								<p>申請者から届いた情報</p>
							</div>
						</div>
						<dl className="request-page-dl">
							<dt>申請者</dt>
							<dd>{request.submitter_name || "匿名"}</dd>
							<dt>連絡先</dt>
							<dd>{request.contact || "未記入"}</dd>
							<dt>作者・配布者</dt>
							<dd>{request.creator_name || "未記入"}</dd>
							<dt>権利者への連絡先</dt>
							<dd>{request.rights_holder_contact || "未記入"}</dd>
							<dt>申請内容</dt>
							<dd className="request-page-details">
								{request.details || "補足はありません"}
							</dd>
							<dt>保全元URL</dt>
							<dd>
								{request.source_url ? (
									<a href={request.source_url} target="_blank" rel="noreferrer">
										{request.source_url} <ExternalLink size={13} />
									</a>
								) : (
									"—"
								)}
							</dd>
							<dt>移設先URL</dt>
							<dd>
								{request.external_url ? (
									<a
										href={request.external_url}
										target="_blank"
										rel="noreferrer"
									>
										{request.external_url} <ExternalLink size={13} />
									</a>
								) : (
									"—"
								)}
							</dd>
							<dt>パスワード</dt>
							<dd>
								{request.has_source_password
									? "申請時に提供あり（暗号化保存）"
									: "未提供"}
							</dd>
						</dl>
					</section>
					{request.intake_file_name && (
						<section className="panel request-info-panel">
							<div className="panel-head">
								<div>
									<h2>申請時の添付ファイル</h2>
									<p>
										権利確認のために送信されたファイル。公開用の保存ファイルとは別です。
									</p>
								</div>
							</div>
							<dl className="request-page-dl">
								<dt>ファイル名</dt>
								<dd>{request.intake_file_name}</dd>
								<dt>サイズ</dt>
								<dd>
									{request.intake_file_size
										? bytes(request.intake_file_size)
										: "不明"}
								</dd>
								<dt>SHA-256</dt>
								<dd>
									<code>{request.intake_file_sha256 || "—"}</code>
								</dd>
								<dt>送信日時</dt>
								<dd>{date(request.intake_file_uploaded_at)}</dd>
							</dl>
							{["rejected", "closed"].includes(request.status) ? (
								<p className="public-footnote">
									申請が却下・終了となったため、添付ファイルは削除済みです。
								</p>
							) : (
								<button
									type="button"
									className="secondary"
									onClick={() =>
										downloadRequestIntakeFile(
											request.id,
											notify,
											request.intake_file_name,
										)
									}
								>
									添付ファイルを取得
								</button>
							)}
						</section>
					)}
					<section className="panel request-files-panel">
						<div className="panel-head">
							<div>
								<div style={{ display: "flex", flexDirection: "row" }}>
									<h2>関連ファイル</h2>
									<span className="type-pill">{filesTotal} 件</span>
								</div>
								<p>この申請に紐付く作品・ファイル</p>
							</div>
							{request.artifact_id && (
								<button
									type="button"
									className="secondary"
									onClick={() =>
										nav(
											`/admin/review?tab=files&artifact_id=${encodeURIComponent(request.artifact_id)}`,
										)
									}
								>
									作品内の全ファイルを一括操作
								</button>
							)}
						</div>
						{!request.artifact_id && !request.file_object_id ? (
							<div className="empty">
								公開カタログのファイルはまだ紐付いていません。添付ファイルがある場合は、上の「申請時の添付ファイル」から確認できます。
							</div>
						) : filesLoading ? (
							<div className="empty">ファイルを読み込んでいます…</div>
						) : filesError ? (
							<div className="empty">
								ファイル一覧を読み込めませんでした：{filesError}
							</div>
						) : files.length ? (
							<div className="request-file-list">
								{files.map((file: Obj) => (
									<article className="request-file-row" key={file.id}>
										<div className="request-file-icon">
											<Files size={18} />
										</div>
										<div className="request-file-info">
											<b>
												{file.original_filename ||
													file.artifact_title ||
													"ファイル名未設定"}
											</b>
											<small>{file.source_url || file.id}</small>
											<div className="request-file-status">
												<Status
													value={
														file.preservation_status || file.status || "queued"
													}
												/>
												<span>
													{file.size_bytes
														? bytes(file.size_bytes)
														: "サイズ未取得"}
												</span>
												<span>
													{file.redistribution_policy === "allowed"
														? "公開許可済み"
														: "一般公開しない"}
												</span>
											</div>
										</div>
										{file.preservation_status === "verified" && (
											<button
												type="button"
												className="secondary"
												disabled={!!downloadingFileID}
												onClick={() => downloadRelatedFile(file)}
											>
												{downloadingFileID === String(file.id)
													? "準備中…"
													: "ダウンロード"}
											</button>
										)}
										<button
											type="button"
											className="secondary"
											onClick={() =>
												nav(
													`/admin/review?tab=files&file_id=${encodeURIComponent(file.id)}`,
												)
											}
										>
											ファイル操作
										</button>
									</article>
								))}
								{filesTotal > filesLimit && (
									<div className="request-file-pagination">
										<span>
											{(filesPage - 1) * filesLimit + 1}～
											{Math.min(filesPage * filesLimit, filesTotal)} 件 / 全
											{filesTotal} 件
										</span>

										<div className="request-file-pagination__controls">
											<button
												type="button"
												disabled={filesLoading || filesPage <= 1}
												onClick={() => setFilesPage((page) => page - 1)}
											>
												前へ
											</button>

											<span className="request-file-pagination__page">
												{filesPage} / {filesTotalPages}
											</span>

											<button
												type="button"
												disabled={filesLoading || filesPage >= filesTotalPages}
												onClick={() => setFilesPage((page) => page + 1)}
											>
												次へ
											</button>
										</div>
									</div>
								)}
							</div>
						) : (
							<div className="empty">関連ファイルはまだありません。</div>
						)}
					</section>
					{role !== "viewer" && (
						<section className="panel request-conversations-panel">
							<div className="panel-head">
								<div>
									<h2>連絡・会話</h2>
									<p>LibreDesk の会話 URL を複数登録できます。</p>
								</div>
							</div>
							<ConversationLinks
								api={api}
								refresh={refresh + localRefresh}
								notify={notify}
								targetType="public_request"
								targetId={request.id}
								role={role}
							/>
						</section>
					)}
				</div>
				{createdCredentials && (
					<section
						className="panel author-credentials"
						aria-labelledby="author-credentials-title"
					>
						<div className="author-credentials-head">
							<span className="author-credentials-icon" aria-hidden="true">
								<KeyRound size={18} />
							</span>
							<div>
								<h2 id="author-credentials-title">
									Authorアカウントを作成しました
								</h2>
								<p>
									初期パスワードはこの画面でのみ表示されます。安全な方法で本人に共有してください。
								</p>
							</div>
						</div>
						<div className="author-credentials-fields">
							<div className="author-credential-field">
								<span className="author-credential-label">メールアドレス</span>
								<div className="author-credential-value">
									<code>{createdCredentials.email}</code>
									<button
										type="button"
										className="credential-btn"
										onClick={() =>
											copyCredential(createdCredentials.email, "email")
										}
									>
										{copiedCredentialField === "email" ? (
											<Check size={13} aria-hidden="true" />
										) : (
											<Copy size={13} aria-hidden="true" />
										)}
										{copiedCredentialField === "email"
											? "コピー済み"
											: "コピー"}
									</button>
								</div>
							</div>
							<div className="author-credential-field">
								<span className="author-credential-label">初期パスワード</span>
								<div className="author-credential-value">
									<code className={showCreatedPassword ? "" : "masked"}>
										{showCreatedPassword
											? createdCredentials.password
											: "••••••••••••"}
									</code>
									<div className="author-credential-buttons">
										<button
											type="button"
											className="credential-btn"
											onClick={() => setShowCreatedPassword((value) => !value)}
											aria-pressed={showCreatedPassword}
										>
											{showCreatedPassword ? (
												<EyeOff size={13} aria-hidden="true" />
											) : (
												<Eye size={13} aria-hidden="true" />
											)}
											{showCreatedPassword ? "隠す" : "表示"}
										</button>
										<button
											type="button"
											className="credential-btn"
											onClick={() =>
												copyCredential(createdCredentials.password, "password")
											}
										>
											{copiedCredentialField === "password" ? (
												<Check size={13} aria-hidden="true" />
											) : (
												<Copy size={13} aria-hidden="true" />
											)}
											{copiedCredentialField === "password"
												? "コピー済み"
												: "コピー"}
										</button>
									</div>
								</div>
							</div>
						</div>
						<div className="author-credentials-footer">
							<button
								type="button"
								className="primary"
								onClick={() =>
									copyCredential(
										`メールアドレス: ${createdCredentials.email}\n初期パスワード: ${createdCredentials.password}`,
										"all",
									)
								}
							>
								{copiedCredentialField === "all" ? (
									<Check size={13} aria-hidden="true" />
								) : (
									<Copy size={13} aria-hidden="true" />
								)}
								{copiedCredentialField === "all"
									? "コピーしました"
									: "認証情報をまとめてコピー"}
							</button>
							<button
								type="button"
								className="secondary"
								onClick={() => {
									setShowCreatedPassword(false);
									setCopiedCredentialField("");
									setCreatedCredentialsByRequestID((current) => {
										const next = { ...current };
										delete next[request.id];
										return next;
									});
								}}
							>
								表示を閉じる
							</button>
						</div>
						<p className="author-credentials-note">
							このパネルを閉じると、初期パスワードは再表示できません。
						</p>
					</section>
				)}

				<aside className="request-page-sidebar">
					{role !== "viewer" && (
						<section className="panel request-action-panel">
							<div className="panel-head">
								<div>
									<h2>申請を処理</h2>
									<p>確認後に状態を更新します。</p>
								</div>
							</div>
							<div className="form-stack">
								<label>
									対応ステータス
									<select
										value={status}
										onChange={(e) => setStatus(e.target.value)}
									>
										<option value="in_review">確認中</option>
										<option
											value="accepted"
											disabled={
												request.request_type === "deletion" && role !== "admin"
											}
										>
											承認
										</option>
										<option value="rejected">却下</option>
										<option value="closed">終了</option>
									</select>
								</label>
								{request.request_type === "preservation" &&
									!request.author_assigned &&
									request.status !== "accepted" &&
									status === "accepted" && (
										<>
											<label>
												作品のauthor
												<select
													value={authorMode}
													onChange={(e) =>
														setAuthorMode(
															e.target.value as "existing" | "create",
														)
													}
												>
													<option value="existing">既存authorに紐付ける</option>
													<option value="create">新しいauthorを作成する</option>
												</select>
											</label>
											{authorMode === "existing" ? (
												<>
													<label>
														紐付け先author
														<select
															value={authorUserID}
															onChange={(e) => {
																const nextID = e.target.value;
																setAuthorUserID(nextID);
																setSelectedAuthor(
																	authorOptions.find(
																		(author) => String(author.id) === nextID,
																	) || null,
																);
															}}
															required
														>
															<option value="">選択してください</option>
															{authorOptions.map((author) => (
																<option key={author.id} value={author.id}>
																	{author.display_name}（{author.email}）
																</option>
															))}
														</select>
													</label>
													{authorsHasMore && (
														<button
															type="button"
															className="small-btn"
															disabled={authorsLoadingMore}
															onClick={loadMoreAuthors}
														>
															{authorsLoadingMore
																? "読み込み中…"
																: "さらに100件読み込む"}
														</button>
													)}
												</>
											) : (
												<label>
													新しいauthorのメールアドレス
													<input
														type="email"
														value={authorEmail}
														onChange={(e) => setAuthorEmail(e.target.value)}
														maxLength={320}
														required
														placeholder="author@example.jp"
														autoComplete="email"
													/>
													<small>
														初期パスワードは安全な乱数で自動生成し、作成後に一度だけ表示します。
													</small>
												</label>
											)}
										</>
									)}
								<label>
									対応理由 *
									<textarea
										rows={4}
										minLength={3}
										value={reason}
										onChange={(e) => setReason(e.target.value)}
										placeholder="判断理由や申請者への連絡メモを入力"
									/>
								</label>
								<button
									type="button"
									className="primary wide"
									disabled={saving || reason.trim().length < 3}
									onClick={saveStatus}
								>
									{saving ? "保存中…" : "対応内容を保存"}
								</button>
							</div>
						</section>
					)}
					{role === "admin" &&
						request.request_type === "preservation" &&
						request.has_public_files && (
							<section className="panel request-action-panel">
								<div className="panel-head">
									<div>
										<h2>Misskeyで告知</h2>
										<p>
											公開ファイルがある作品を Misskey
											に投稿して保全決定を告知します。
										</p>
									</div>
								</div>
								<div className="form-stack">
									<label>
										タグ（任意）
										<input
											value={misskeyTag}
											onChange={(e) => setMisskeyTag(e.target.value)}
											maxLength={80}
											placeholder="例: 東方Project"
										/>
										<small># は自動で付きます。空白は詰めて投稿します。</small>
									</label>
									<label>
										配布者名 *
										<input
											value={misskeyDistributor}
											onChange={(e) => setMisskeyDistributor(e.target.value)}
											maxLength={120}
											required
										/>
									</label>
									<label>
										ジャンル *
										<input
											value={misskeyGenre}
											onChange={(e) => setMisskeyGenre(e.target.value)}
											maxLength={120}
											placeholder="例: ゲーム"
											required
										/>
									</label>
									<label>
										アップローダー名 *
										<input
											value={misskeyUploader}
											onChange={(e) => setMisskeyUploader(e.target.value)}
											maxLength={120}
											required
										/>
									</label>
									<button
										type="button"
										className="primary wide"
										disabled={
											misskeyBusy ||
											!misskeyDistributor.trim() ||
											!misskeyGenre.trim() ||
											!misskeyUploader.trim()
										}
										onClick={postToMisskey}
									>
										{misskeyBusy ? "投稿中…" : "Misskeyに投稿"}
									</button>
									{misskeyError && (
										<p className="public-error">{misskeyError}</p>
									)}
									{misskeyPosted && (
										<div className="info-card">
											<div>
												<b>投稿しました</b>
												{misskeyMessage && (
													<p>
														<a
															href={misskeyMessage}
															target="_blank"
															rel="noreferrer"
														>
															{misskeyMessage}
														</a>
													</p>
												)}
											</div>
										</div>
									)}
								</div>
							</section>
						)}
					{role === "admin" &&
						["redistribution_assistance", "publisher_assistance"].includes(
							request.request_type,
						) &&
						request.intake_file_name &&
						request.status === "accepted" &&
						!request.artifact_id &&
						!request.file_object_id && (
							<section className="panel request-action-panel">
								<div className="panel-head">
									<div>
										<h2>許諾確認後の保全</h2>
										<p>
											権利者の再配布許諾と配布条件を確認した後に実行します。添付ファイルは自動ウイルス検査されません。
										</p>
									</div>
								</div>
								<div className="form-stack">
									<p>
										ファイルを非公開の保存ノードへ保全します。これだけでは一般公開・ダウンロードは有効になりません。
									</p>
									<button
										type="button"
										className="primary wide"
										disabled={intakeIngesting}
										onClick={ingestAcceptedUpload}
									>
										{intakeIngesting
											? "登録中…"
											: "許諾確認済み：カタログ登録・保全"}
									</button>
									{intakeIngestMessage && (
										<div className="info-card">
											<div>
												<b>処理結果</b>
												<p>{intakeIngestMessage}</p>
											</div>
										</div>
									)}
								</div>
							</section>
						)}
					{role === "admin" &&
						request.request_type === "preservation" &&
						request.source_url &&
						["pending", "in_review"].includes(request.status) && (
							<section className="panel request-action-panel">
								<div className="panel-head">
									<div>
										<h2>保全を実行</h2>
										<p>ファイルを取得して保存タスクを登録します。</p>
									</div>
								</div>
								<div className="form-stack">
									<label>
										ダウンロードパスワード（任意）
										<input
											type="password"
											maxLength={1024}
											autoComplete="off"
											value={password}
											onChange={(e) => setPassword(e.target.value)}
											placeholder={
												request.has_source_password
													? "申請時に提供済み。上書きする場合のみ入力"
													: "必要な場合に入力"
											}
										/>
										<small>
											空欄なら申請時に暗号化保存されたパスワードを使用します。追加認証は回避しません。
										</small>
									</label>
									<label className="check-label">
										<input
											type="checkbox"
											checked={terms}
											onChange={(e) => setTerms(e.target.checked)}
										/>{" "}
										利用規約を確認しました
									</label>
									<button
										type="button"
										className="primary wide"
										disabled={!terms || preserving}
										onClick={beginPreservation}
									>
										{preserving ? "処理中…" : "URLを調査・取得タスク登録"}
									</button>
									{preserveMessage && (
										<div className="info-card">
											<div>
												<b>処理結果</b>
												<p>{preserveMessage}</p>
											</div>
										</div>
									)}
									{candidates.length > 0 && (
										<>
											<div className="candidate-list">
												{candidates.map((item: Obj) => (
													<label className="candidate-row" key={item.url}>
														<input
															type="checkbox"
															checked={selectedURLs.includes(item.url)}
															onChange={(e) =>
																setSelectedURLs((old) =>
																	e.target.checked
																		? [...old, item.url]
																		: old.filter((x) => x !== item.url),
																)
															}
														/>
														<span>
															<b>{item.label || "ファイル候補"}</b>
															<small>{item.url}</small>
														</span>
													</label>
												))}
											</div>
											<button
												type="button"
												className="secondary"
												onClick={() =>
													setSelectedURLs(candidates.map((x: Obj) => x.url))
												}
											>
												すべて選択
											</button>
											<button
												type="button"
												className="primary wide"
												disabled={preserving || selectedURLs.length === 0}
												onClick={queueSelected}
											>
												選択した {selectedURLs.length} 件を保全
											</button>
										</>
									)}
								</div>
							</section>
						)}
				</aside>
			</div>
		</div>
	);
}
