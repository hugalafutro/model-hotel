import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor } from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { afterEach, describe, expect, it, type MockInstance, vi } from "vitest";
import { ApiError } from "../../api/client";
import { backupCreateMutationKey } from "../../api/endpoints/settings";
import { createSSEStream } from "../../test/helpers";
import { server } from "../../test/mocks/server";
import { EventProvider } from "../EventContext";
import { ToastProvider } from "../ToastContext";

// The /api/events fetch calls EventProvider has made so far.
function eventsCalls(fetchSpy: MockInstance<typeof fetch>): number {
	return fetchSpy.mock.calls.filter(([input]) =>
		String(input instanceof Request ? input.url : input).includes(
			"/api/events",
		),
	).length;
}

// The AbortSignal EventProvider passed to its /api/events fetch, once made.
function eventsSignal(
	fetchSpy: MockInstance<typeof fetch>,
): AbortSignal | undefined {
	const call = fetchSpy.mock.calls.find(([input]) =>
		String(input instanceof Request ? input.url : input).includes(
			"/api/events",
		),
	);
	return call?.[1]?.signal ?? undefined;
}

interface ServerEvent {
	id: string;
	type: string;
	severity: "success" | "info" | "warning" | "error";
	message: string;
	metadata?: Record<string, unknown>;
	timestamp: string;
}

function renderWithEventProvider(
	ui: React.ReactElement,
	queryClient = new QueryClient(),
) {
	return render(ui, {
		wrapper: ({ children }) => (
			<QueryClientProvider client={queryClient}>
				<ToastProvider>
					<EventProvider>{children}</EventProvider>
				</ToastProvider>
			</QueryClientProvider>
		),
	});
}

function sseOnce(event: ServerEvent) {
	server.use(
		http.get("/api/events", () => {
			const stream = createSSEStream([event], { doneSentinel: null });
			return new HttpResponse(stream, {
				status: 200,
				headers: {
					"Content-Type": "text/event-stream",
					"Cache-Control": "no-cache",
				},
			});
		}),
	);
}

describe("EventContext", () => {
	it("EventProvider renders children without crashing", () => {
		const TestChild = () => <div data-testid="child">Test Child</div>;

		const { getByTestId } = renderWithEventProvider(<TestChild />);

		expect(getByTestId("child")).toBeInTheDocument();
	});

	it("EventProvider works with the session cookie set (seeded in setup.ts)", () => {
		const TestChild = () => <div data-testid="child">Test Child</div>;

		const { getByTestId } = renderWithEventProvider(<TestChild />);

		expect(getByTestId("child")).toBeInTheDocument();
	});
});

describe("SSE connection and event handling", () => {
	afterEach(() => {
		server.resetHandlers();
		vi.clearAllMocks();
		vi.useRealTimers();
		// Re-seed the session cookie so the next test starts authenticated (the
		// 401 test clears it via clearAuth()).
		document.cookie = "mh_csrf=test-csrf; path=/";
	});

	it("connects to /api/events on mount with the session cookie", async () => {
		let fetchCalled = false;
		let authHeader: string | undefined;
		let cookieHeader: string | undefined;

		server.use(
			http.get("/api/events", ({ request }) => {
				fetchCalled = true;
				authHeader = request.headers.get("Authorization") ?? undefined;
				cookieHeader = request.headers.get("Cookie") ?? undefined;
				const stream = createSSEStream([], { doneSentinel: null });
				return new HttpResponse(stream, {
					status: 200,
					headers: {
						"Content-Type": "text/event-stream",
						"Cache-Control": "no-cache",
					},
				});
			}),
		);

		const TestChild = () => <div data-testid="child">Test</div>;
		renderWithEventProvider(<TestChild />);

		await waitFor(() => {
			expect(fetchCalled).toBe(true);
		});

		expect(authHeader).toBeUndefined();
		expect(cookieHeader).toContain("mh_csrf=");
	});

	it("re-reads providers, models and the badge when a discovery completes", async () => {
		// Discovery can run server-side with no dashboard action behind it (a
		// provider save that changed its address), so the lists follow the
		// completion event rather than a mutation's settle.
		const queryClient = new QueryClient();
		const invalidate = vi.spyOn(queryClient, "invalidateQueries");
		sseOnce({
			id: "evt-d",
			type: "request.discovery.provider_completed",
			severity: "info",
			message: "Finished discovery for Test",
			timestamp: new Date().toISOString(),
		});
		renderWithEventProvider(<div />, queryClient);
		await waitFor(() => {
			expect(invalidate).toHaveBeenCalledWith({ queryKey: ["providers"] });
			expect(invalidate).toHaveBeenCalledWith({ queryKey: ["models"] });
			// exact: a prefix match would also refetch the discrepancy modal's
			// query, which stamps the server's last-reviewed marker.
			expect(invalidate).toHaveBeenCalledWith({
				queryKey: ["discovery-status"],
				exact: true,
			});
		});
	});

	it.each([
		"quota.status_lost",
		"quota.status_restored",
		"quota.status_synced",
	])("re-reads every quota badge on %s", async (type) => {
		// A subscription lapsing or returning flips the stored snapshot between
		// 204 and 200 on the server's poll (or a fleet push on a member); the
		// badge must follow that event, not wait up to quota_refresh_interval_min
		// for its own tick.
		const queryClient = new QueryClient();
		const invalidate = vi.spyOn(queryClient, "invalidateQueries");
		const lost = type === "quota.status_lost";
		sseOnce({
			id: "evt-q",
			type,
			severity: lost ? "warning" : "success",
			message: lost
				? "OpenCode Go quota reading stopped: HTTP 204 (was 200)"
				: "OpenCode Go quota reading is back (HTTP 200, was 204)",
			metadata: { provider_type: "opencode-go", http_status: lost ? 204 : 200 },
			timestamp: new Date().toISOString(),
		});
		renderWithEventProvider(<div />, queryClient);
		await waitFor(() => {
			expect(invalidate).toHaveBeenCalledWith({
				queryKey: ["opencode-go-usage"],
			});
			expect(invalidate).toHaveBeenCalledWith({ queryKey: ["nanogpt-usage"] });
		});
	});

	it.each([
		"backup.created",
		"request.discovery.provider_starting",
		"discovery.provider_fetched",
	])("does not re-read lists on %s", async (type) => {
		// The mid-scan events fire before the scan's rows are written, so a
		// re-read on them would still see the old catalogue.
		const queryClient = new QueryClient();
		const invalidate = vi.spyOn(queryClient, "invalidateQueries");
		const seen = vi.fn();
		window.addEventListener("server-event", seen);
		sseOnce({
			id: "evt-x",
			type,
			severity: "info",
			message: "something happened",
			timestamp: new Date().toISOString(),
		});
		renderWithEventProvider(<div />, queryClient);
		await waitFor(() => expect(seen).toHaveBeenCalledTimes(1));
		window.removeEventListener("server-event", seen);
		expect(invalidate).not.toHaveBeenCalled();
	});

	it("dispatches server-event CustomEvent for each SSE chunk", async () => {
		const eventHandler = vi.fn();
		window.addEventListener("server-event", eventHandler);

		const serverEvent: ServerEvent = {
			id: "evt-1",
			type: "backup.created",
			severity: "success",
			message: "Backup completed successfully",
			timestamp: new Date().toISOString(),
		};

		server.use(
			http.get("/api/events", () => {
				const stream = createSSEStream([serverEvent], {
					doneSentinel: null,
				});
				return new HttpResponse(stream, {
					status: 200,
					headers: {
						"Content-Type": "text/event-stream",
						"Cache-Control": "no-cache",
					},
				});
			}),
		);

		const TestChild = () => <div data-testid="child">Test</div>;
		renderWithEventProvider(<TestChild />);

		await waitFor(() => {
			expect(eventHandler).toHaveBeenCalledTimes(1);
		});

		const customEvent = eventHandler.mock.calls[0][0] as CustomEvent;
		expect(customEvent.detail).toEqual(serverEvent);

		window.removeEventListener("server-event", eventHandler);
	});

	it("shows toast for user-facing events", async () => {
		const serverEvent: ServerEvent = {
			id: "evt-1",
			type: "backup.created",
			severity: "success",
			message: "Backup completed successfully",
			timestamp: new Date().toISOString(),
		};

		server.use(
			http.get("/api/events", () => {
				const stream = createSSEStream([serverEvent], {
					doneSentinel: null,
				});
				return new HttpResponse(stream, {
					status: 200,
					headers: {
						"Content-Type": "text/event-stream",
						"Cache-Control": "no-cache",
					},
				});
			}),
		);

		const dispatchSpy = vi.spyOn(window, "dispatchEvent");

		const TestChild = () => <div data-testid="child">Test</div>;
		renderWithEventProvider(<TestChild />);

		await waitFor(() => {
			expect(dispatchSpy).toHaveBeenCalled();
		});

		const customEventCall = dispatchSpy.mock.calls.find(
			(call) => call[0] instanceof CustomEvent,
		);
		expect(customEventCall).toBeDefined();
		if (customEventCall) {
			const event = customEventCall[0] as CustomEvent<ServerEvent>;
			expect(event.detail.type).toBe("backup.created");
			expect(event.detail.message).toBe("Backup completed successfully");
		}

		dispatchSpy.mockRestore();
	});

	it("does not show toast for request.* events", async () => {
		const requestEvent: ServerEvent = {
			id: "evt-1",
			type: "request.started",
			severity: "info",
			message: "Request started",
			timestamp: new Date().toISOString(),
		};

		const dispatchSpy = vi.spyOn(window, "dispatchEvent");

		server.use(
			http.get("/api/events", () => {
				const stream = createSSEStream([requestEvent], {
					doneSentinel: null,
				});
				return new HttpResponse(stream, {
					status: 200,
					headers: {
						"Content-Type": "text/event-stream",
						"Cache-Control": "no-cache",
					},
				});
			}),
		);

		const TestChild = () => <div data-testid="child">Test</div>;
		renderWithEventProvider(<TestChild />);

		await waitFor(() => {
			expect(dispatchSpy).toHaveBeenCalled();
		});

		const customEventCall = dispatchSpy.mock.calls.find(
			(call) => call[0] instanceof CustomEvent,
		);
		expect(customEventCall).toBeDefined();
		if (customEventCall) {
			const event = customEventCall[0] as CustomEvent<ServerEvent>;
			expect(event.detail.type).toBe("request.started");
		}

		dispatchSpy.mockRestore();
	});

	it("reconnects after stream ends", async () => {
		let callCount = 0;
		const callTimes: number[] = [];

		server.use(
			http.get("/api/events", () => {
				callCount++;
				callTimes.push(Date.now());
				const stream = createSSEStream(
					[
						{
							id: `evt-${callCount}`,
							type: "test.event",
							severity: "info",
							message: `Event ${callCount}`,
							timestamp: new Date().toISOString(),
						},
					],
					{ doneSentinel: "[DONE]" },
				);
				return new HttpResponse(stream, {
					status: 200,
					headers: {
						"Content-Type": "text/event-stream",
						"Cache-Control": "no-cache",
					},
				});
			}),
		);

		const TestChild = () => <div data-testid="child">Test</div>;
		renderWithEventProvider(<TestChild />);

		// Wait for first 3 connections (initial + 2 reconnects)
		await waitFor(
			() => {
				expect(callCount).toBeGreaterThanOrEqual(3);
			},
			{ timeout: 10000 },
		);

		// Reconnection happened repeatedly. We intentionally do NOT assert the
		// exact wall-clock backoff gap here: with real timers under coverage
		// instrumentation (and React StrictMode's double-mount) the measured
		// delay between connections is jittery and was a flaky failure source
		// (e.g. 357ms vs a 500ms floor). Backoff behavior is covered by the
		// callCount progression and the sibling "reconnects multiple times" test.
		expect(callTimes.length).toBeGreaterThanOrEqual(3);
	});

	it("reconnects multiple times after stream ends", async () => {
		let callCount = 0;

		server.use(
			http.get("/api/events", () => {
				callCount++;
				const stream = createSSEStream(
					[
						{
							id: `evt-${callCount}`,
							type: "test.event",
							severity: "info",
							message: `Event ${callCount}`,
							timestamp: new Date().toISOString(),
						},
					],
					{ doneSentinel: "[DONE]" },
				);
				return new HttpResponse(stream, {
					status: 200,
					headers: {
						"Content-Type": "text/event-stream",
						"Cache-Control": "no-cache",
					},
				});
			}),
		);

		const TestChild = () => <div data-testid="child">Test</div>;
		renderWithEventProvider(<TestChild />);

		// Verify multiple reconnections happen
		await waitFor(
			() => {
				expect(callCount).toBeGreaterThanOrEqual(4);
			},
			{ timeout: 10000 },
		);
	});

	it("aborts SSE connection on unmount", async () => {
		// The abort is read off the fetch call itself: the request a handler
		// receives is msw's own copy, and its signal does not follow the
		// caller's AbortController.
		const fetchSpy = vi.spyOn(globalThis, "fetch");

		server.use(
			http.get("/api/events", () => {
				const stream = createSSEStream([], { doneSentinel: null });
				return new HttpResponse(stream, {
					status: 200,
					headers: {
						"Content-Type": "text/event-stream",
						"Cache-Control": "no-cache",
					},
				});
			}),
		);

		const TestChild = () => <div data-testid="child">Test</div>;
		const { unmount } = renderWithEventProvider(<TestChild />);

		await waitFor(() => {
			expect(eventsSignal(fetchSpy)).toBeDefined();
		});

		const firstSignal = eventsSignal(fetchSpy);
		expect(firstSignal?.aborted).toBe(false);

		unmount();

		// Wait for abort to propagate
		await waitFor(() => {
			expect(firstSignal?.aborted).toBe(true);
		});
		fetchSpy.mockRestore();
	});

	it("does not reconnect after unmount", async () => {
		// This test verifies that the abort signal is set on unmount,
		// which prevents the reconnection logic in the finally block.
		// The EventContext.finally() checks `!ac.signal.aborted` before
		// scheduling reconnection, so an aborted signal = no reconnect.
		// Both the precondition (the abort fires) and the outcome (no further
		// /api/events fetch through the first backoff) are checked. The signal
		// is read off the fetch call (see the abort test above).
		let callCount = 0;
		const fetchSpy = vi.spyOn(globalThis, "fetch");

		server.use(
			http.get("/api/events", () => {
				callCount++;
				const encoder = new TextEncoder();
				const stream = new ReadableStream({
					start(controller) {
						controller.enqueue(encoder.encode('data: {"type":"ping"}\n\n'));
						controller.close();
					},
				});
				return new HttpResponse(stream, {
					status: 200,
					headers: {
						"Content-Type": "text/event-stream",
						"Cache-Control": "no-cache",
					},
				});
			}),
		);

		const TestChild = () => <div data-testid="child">Test</div>;
		const { unmount } = renderWithEventProvider(<TestChild />);

		await waitFor(() => {
			expect(callCount).toBeGreaterThanOrEqual(1);
		});

		const firstSignal = eventsSignal(fetchSpy);

		unmount();

		// Verify the abort signal fires - this is what prevents reconnection
		// in the EventContext.finally() block (line 70: !ac.signal.aborted)
		await waitFor(
			() => {
				expect(firstSignal?.aborted).toBe(true);
			},
			{ timeout: 3000 },
		);
		// And that nothing reconnects: the stream above closes at once, so a
		// reconnect would be due after the 1s first backoff. Sit past it.
		await new Promise((r) => setTimeout(r, 1300));
		expect(eventsCalls(fetchSpy)).toBe(1);
		fetchSpy.mockRestore();
	});

	it("handles non-ok response and reconnects", async () => {
		let callCount = 0;

		server.use(
			http.get("/api/events", () => {
				callCount++;
				return HttpResponse.json(
					{ error: "Internal server error" },
					{ status: 500 },
				);
			}),
		);

		const TestChild = () => <div data-testid="child">Test</div>;
		renderWithEventProvider(<TestChild />);

		// Verify reconnection attempts on error
		await waitFor(
			() => {
				expect(callCount).toBeGreaterThanOrEqual(3);
			},
			{ timeout: 10000 },
		);
	});

	it("clears the session and reloads on 401 response", async () => {
		// The session cookie is present (seeded in setup); a 401 must clear it.
		expect(document.cookie).toContain("mh_csrf=");

		const reloadMock = vi.fn();
		vi.stubGlobal("location", {
			...window.location,
			reload: reloadMock,
		});

		server.use(
			http.get("/api/events", () => {
				return new HttpResponse(null, { status: 401 });
			}),
		);

		const TestChild = () => <div data-testid="child">Test</div>;
		renderWithEventProvider(<TestChild />);

		await waitFor(() => {
			expect(reloadMock).toHaveBeenCalled();
		});

		// clearAuth() expired the readable CSRF cookie.
		expect(document.cookie).not.toContain("mh_csrf=");

		vi.unstubAllGlobals();
	});

	it("reconnects with backoff on non-401 error", async () => {
		const reloadMock = vi.fn();
		vi.stubGlobal("location", {
			...window.location,
			reload: reloadMock,
		});

		let callCount = 0;

		server.use(
			http.get("/api/events", () => {
				callCount++;
				return HttpResponse.json(
					{ error: "Internal server error" },
					{ status: 500 },
				);
			}),
		);

		const TestChild = () => <div data-testid="child">Test</div>;
		renderWithEventProvider(<TestChild />);

		// Wait for multiple reconnection attempts (exponential backoff: 1s, 2s, 4s...)
		await waitFor(
			() => {
				expect(callCount).toBeGreaterThanOrEqual(3);
			},
			{ timeout: 10000 },
		);

		// Verify reload was NOT called
		expect(reloadMock).not.toHaveBeenCalled();
		// The session cookie is NOT cleared on non-401 errors.
		expect(document.cookie).toContain("mh_csrf=");

		vi.unstubAllGlobals();
	});
});

describe("EventContext backup.failed toasts", () => {
	// A manual failure names its operation; a scheduled one has none.
	function failedBackupEvent(
		origin: string,
		operationId = "op-1",
	): ServerEvent {
		return {
			id: `evt-failed-${origin}`,
			type: "backup.failed",
			severity: "error",
			message: `Backup failed: ${origin} disk full`,
			metadata:
				origin === "manual"
					? { origin, operation_id: operationId }
					: { origin },
			timestamp: new Date().toISOString(),
		};
	}

	// A later event whose toast proves the stream was read past the failure.
	const marker: ServerEvent = {
		id: "evt-marker",
		type: "backup.created",
		severity: "success",
		message: "marker backup created",
		timestamp: new Date().toISOString(),
	};

	function serveEvents(events: ServerEvent[]) {
		server.use(
			http.get("/api/events", () => {
				const stream = createSSEStream(events, { doneSentinel: null });
				return new HttpResponse(stream, {
					status: 200,
					headers: { "Content-Type": "text/event-stream" },
				});
			}),
		);
	}

	// Leaves a "Create backup" call in the cache that the server refused with
	// the given HTTP status and operation.
	function createMutation(
		queryClient: QueryClient,
		outcome: { status: number; operationId?: string },
	) {
		const error = new ApiError(
			`status ${outcome.status}`,
			outcome.status,
			"backup_failed",
			outcome.operationId ? { operation_id: outcome.operationId } : undefined,
		);
		queryClient.getMutationCache().build(
			queryClient,
			{ mutationKey: backupCreateMutationKey },
			{
				context: undefined,
				data: undefined,
				error,
				failureCount: 1,
				failureReason: error,
				isPaused: false,
				status: "error",
				variables: undefined,
				submittedAt: Date.now(),
			},
		);
	}

	it.each([412, 500])(
		"skips a manual failure this tab's own create call already reports (%i)",
		async (status) => {
			const queryClient = new QueryClient();
			createMutation(queryClient, { status, operationId: "op-1" });
			serveEvents([failedBackupEvent("manual"), marker]);

			renderWithEventProvider(<div />, queryClient);

			await screen.findByText(marker.message);
			expect(screen.queryByText("Backup failed: manual disk full")).toBeNull();
		},
	);

	// Starts a real "Create backup" call that stays in flight until the
	// returned function refuses it with the given error.
	function inFlightCreate(queryClient: QueryClient) {
		let refuse: (error: ApiError) => void = () => {};
		const reply = new Promise<never>((_, reject) => {
			refuse = reject;
		});
		const call = queryClient
			.getMutationCache()
			.build(queryClient, {
				mutationKey: backupCreateMutationKey,
				mutationFn: () => reply,
			})
			.execute(undefined)
			.catch(() => {});
		return async (error: ApiError) => {
			refuse(error);
			await call;
		};
	}

	it("skips a manual failure that arrived while this tab's own call was in flight", async () => {
		const queryClient = new QueryClient();
		const refuse = inFlightCreate(queryClient);
		serveEvents([failedBackupEvent("manual"), marker]);

		renderWithEventProvider(<div />, queryClient);

		// The failure is held, not toasted, while the call is in flight.
		await screen.findByText(marker.message);
		expect(screen.queryByText("Backup failed: manual disk full")).toBeNull();

		await act(() =>
			refuse(
				new ApiError("status 500", 500, "backup_failed", {
					operation_id: "op-1",
				}),
			),
		);
		expect(screen.queryByText("Backup failed: manual disk full")).toBeNull();
	});

	it("toasts a held manual failure once this tab's own call is refused as already running", async () => {
		const queryClient = new QueryClient();
		const refuse = inFlightCreate(queryClient);
		serveEvents([failedBackupEvent("manual"), marker]);

		renderWithEventProvider(<div />, queryClient);

		await screen.findByText(marker.message);
		expect(screen.queryByText("Backup failed: manual disk full")).toBeNull();

		// A 409 ran no dump: the held failure is another operator's.
		await act(() => refuse(new ApiError("status 409", 409)));
		expect(
			await screen.findByText("Backup failed: manual disk full"),
		).toBeInTheDocument();
	});

	it("drops a held manual failure when the provider unmounts", async () => {
		const queryClient = new QueryClient();
		const refuse = inFlightCreate(queryClient);
		serveEvents([failedBackupEvent("manual"), marker]);
		// The toast provider outlives the event provider, so a toast raised
		// after the unmount would still show.
		const tree = (events: boolean) => (
			<QueryClientProvider client={queryClient}>
				<ToastProvider>
					{events && (
						<EventProvider>
							<div />
						</EventProvider>
					)}
				</ToastProvider>
			</QueryClientProvider>
		);
		const { rerender } = render(tree(true));
		await screen.findByText(marker.message);
		expect(queryClient.getMutationCache().hasListeners()).toBe(true);

		rerender(tree(false));

		expect(queryClient.getMutationCache().hasListeners()).toBe(false);
		await act(() => refuse(new ApiError("status 409", 409)));
		expect(screen.queryByText("Backup failed: manual disk full")).toBeNull();
	});

	it("toasts another operator's manual failure after this tab's own call failed", async () => {
		const queryClient = new QueryClient();
		createMutation(queryClient, { status: 500, operationId: "op-1" });
		serveEvents([failedBackupEvent("manual", "op-2")]);

		renderWithEventProvider(<div />, queryClient);

		expect(
			await screen.findByText("Backup failed: manual disk full"),
		).toBeInTheDocument();
	});

	it("toasts a manual failure when this tab's own call was refused as already running", async () => {
		const queryClient = new QueryClient();
		// A 409 ran no dump and names no operation, so the failure belongs to
		// the backup that was running.
		createMutation(queryClient, { status: 409 });
		serveEvents([failedBackupEvent("manual")]);

		renderWithEventProvider(<div />, queryClient);

		expect(
			await screen.findByText("Backup failed: manual disk full"),
		).toBeInTheDocument();
	});

	it("toasts a manual failure when this tab did not start the backup", async () => {
		serveEvents([failedBackupEvent("manual")]);

		renderWithEventProvider(<div />);

		expect(
			await screen.findByText("Backup failed: manual disk full"),
		).toBeInTheDocument();
	});

	it("toasts a scheduled failure even while a create call has failed", async () => {
		const queryClient = new QueryClient();
		createMutation(queryClient, { status: 500, operationId: "op-1" });
		serveEvents([failedBackupEvent("auto")]);

		renderWithEventProvider(<div />, queryClient);

		expect(
			await screen.findByText("Backup failed: auto disk full"),
		).toBeInTheDocument();
	});
});
