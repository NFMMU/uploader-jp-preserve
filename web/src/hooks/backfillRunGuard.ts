// createBackfillRunGuard tracks which backfill run owns the screen.
//
// A monitor (poll loop) must only apply responses for the run that currently
// owns the screen. A start click claims the screen immediately, even before the
// POST returns the new run id, so a response from the previous run that lands
// while the POST is in flight can never change the state or end the newer run's
// monitoring.
export type BackfillRunGuard = {
	beginStart(): void;
	adopt(runId: string): void;
	restoreAllowed(): boolean;
	accepts(runId: string): boolean;
};

export function createBackfillRunGuard(): BackfillRunGuard {
	let current = "";
	let started = false;
	return {
		beginStart() {
			started = true;
			current = "";
		},
		adopt(runId) {
			current = runId;
		},
		restoreAllowed() {
			return !started && current === "";
		},
		accepts(runId) {
			return current === runId;
		},
	};
}
