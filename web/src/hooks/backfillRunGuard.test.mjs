import assert from "node:assert/strict";
import test from "node:test";
import { createBackfillRunGuard } from "./backfillRunGuard.ts";

test("a start disables the previous monitor until the new run id is known", () => {
	const guard = createBackfillRunGuard();
	guard.adopt("run-a");
	assert.equal(guard.accepts("run-a"), true);

	// The POST is still in flight: the old monitor must already be ignored.
	guard.beginStart();
	assert.equal(guard.accepts("run-a"), false);
	assert.equal(guard.accepts("run-b"), false);

	guard.adopt("run-b");
	assert.equal(guard.accepts("run-a"), false);
	assert.equal(guard.accepts("run-b"), true);
});

test("restore is ignored after a start click", () => {
	const guard = createBackfillRunGuard();
	assert.equal(guard.restoreAllowed(), true);
	guard.beginStart();
	assert.equal(guard.restoreAllowed(), false);
});

test("restore is ignored once a run already owns the screen", () => {
	const guard = createBackfillRunGuard();
	guard.adopt("run-a");
	assert.equal(guard.restoreAllowed(), false);
});
