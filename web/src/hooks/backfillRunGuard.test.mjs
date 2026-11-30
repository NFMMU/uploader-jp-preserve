import assert from "node:assert/strict";
import test from "node:test";
import { createBackfillRunGuard } from "./backfillRunGuard.ts";

test("a start disables the previous monitor until the new run id is known", () => {
	const guard = createBackfillRunGuard();
	const first = guard.beginStart();
	guard.adopt("run-a", first);
	assert.equal(guard.accepts("run-a", first), true);

	// The POST is still in flight: the old monitor must already be ignored.
	const second = guard.beginStart();
	assert.equal(guard.accepts("run-a", first), false);
	assert.equal(guard.accepts("run-b", second), false);

	guard.adopt("run-b", second);
	assert.equal(guard.accepts("run-a", first), false);
	assert.equal(guard.accepts("run-b", second), true);
});

test("re-adopting the same run id does not revive the previous monitor", () => {
	const guard = createBackfillRunGuard();
	const first = guard.beginStart();
	guard.adopt("run-a", first);

	// "already_running" returns the same id, but the old monitor belongs to an
	// older generation and must not be allowed to change the screen.
	const second = guard.beginStart();
	guard.adopt("run-a", second);
	assert.equal(guard.accepts("run-a", first), false);
	assert.equal(guard.accepts("run-a", second), true);
});

test("an adopt from an older generation is ignored", () => {
	const guard = createBackfillRunGuard();
	const first = guard.beginStart();
	const second = guard.beginStart();
	assert.equal(guard.adopt("run-a", first), false);
	assert.equal(guard.accepts("run-a", second), false);
});

test("restore is ignored after a start click", () => {
	const guard = createBackfillRunGuard();
	assert.equal(guard.restoreAllowed(), true);
	guard.beginStart();
	assert.equal(guard.restoreAllowed(), false);
});

test("restore is ignored once a run already owns the screen", () => {
	const guard = createBackfillRunGuard();
	const gen = guard.beginStart();
	guard.adopt("run-a", gen);
	assert.equal(guard.restoreAllowed(), false);
});
