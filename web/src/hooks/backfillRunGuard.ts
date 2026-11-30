// createBackfillRunGuard tracks which backfill run owns the screen.
//
// A monitor (poll loop) must only apply responses for the run that currently
// owns the screen. Checking the run id alone is not enough: a start click can
// receive "already_running" for the same id, and the previous monitor for that
// id must still be ignored. Each start therefore begins a new generation, and
// every monitor is bound to the generation that created it.
export type BackfillRunGuard = {
	beginStart(): number;
	adopt(runId: string, generation: number): boolean;
	generation(): number;
	restoreAllowed(): boolean;
	accepts(runId: string, generation: number): boolean;
};

export function createBackfillRunGuard(): BackfillRunGuard {
	let current = "";
	let started = false;
	let generation = 0;
	return {
		beginStart() {
			started = true;
			current = "";
			generation += 1;
			return generation;
		},
		adopt(runId, gen) {
			if (gen !== generation) return false;
			current = runId;
			return true;
		},
		generation() {
			return generation;
		},
		restoreAllowed() {
			return !started && current === "";
		},
		accepts(runId, gen) {
			return gen === generation && current === runId;
		},
	};
}
