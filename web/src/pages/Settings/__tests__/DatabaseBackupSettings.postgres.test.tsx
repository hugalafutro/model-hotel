import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { HttpResponse, http } from "msw";
import { beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "../../../i18n";
import { mockSystemStats } from "../../../test/mocks/data";
import { server } from "../../../test/mocks/server";
import { renderWithProviders } from "../../../test/utils";
import { DatabaseBackupSettings } from "../DatabaseBackupSettings";

// The PostgreSQL version line and the coded backup/restore refusals. Every
// expected string is read back through i18next by key, so the suite does not
// depend on the active locale.
const tr = (key: string, opts?: Record<string, unknown>) =>
	i18n.t(key, opts ?? {}) as string;

// Serves /api/system with the given db fields; the returned spy records each
// reply sent.
function serveSystemDb(db: Record<string, unknown>) {
	const served = vi.fn();
	server.use(
		http.get("/api/system", () => {
			served();
			return HttpResponse.json({
				...mockSystemStats,
				db: { ...mockSystemStats.db, ...db },
			});
		}),
	);
	return served;
}

function renderCard() {
	renderWithProviders(
		<DatabaseBackupSettings collapsed={false} onToggle={vi.fn()} />,
	);
}

describe("DatabaseBackupSettings PostgreSQL version and coded errors", () => {
	beforeEach(() => {
		server.resetHandlers();
		server.use(http.get("/api/backups", () => HttpResponse.json([])));
	});

	it("shows the database server version when the server reports one", async () => {
		serveSystemDb({ server_version: "18.7", server_version_num: 180007 });
		renderCard();

		expect(
			await screen.findByText(
				tr("settings.backup.serverVersion", { version: "18.7" }),
			),
		).toBeInTheDocument();
	});

	it("renders no version line when the server reports none", async () => {
		const served = serveSystemDb({});
		renderCard();

		// Wait for the /api/system reply, then let React Query render it, so the
		// assertion sees the card with the reply rather than before it.
		await waitFor(() => expect(served).toHaveBeenCalled());
		await new Promise((r) => setTimeout(r, 0));
		expect(screen.queryByTestId("backup-server-version")).toBeNull();
	});

	it("words a create refused for want of a usable client", async () => {
		server.use(
			http.post("/api/backups", () =>
				HttpResponse.json(
					{
						code: "backup_no_usable_client",
						error: "no pg_dump for server 19",
						server_major: 19,
						client_majors: [16, 18],
					},
					{ status: 412 },
				),
			),
		);
		const user = userEvent.setup();
		renderCard();

		await user.click(
			await screen.findByRole("button", {
				name: tr("settings.backup.createBackup"),
			}),
		);

		expect(
			await screen.findByText(
				tr("settings.backup.backupFailed", {
					message: tr("settings.backup.errors.noUsableClient", {
						server: 19,
						clients: "16, 18",
					}),
				}),
			),
		).toBeInTheDocument();
	});

	it("words a restore refused because the dump is newer than the client", async () => {
		server.use(
			http.post("/api/backups/restore", () =>
				HttpResponse.json(
					{
						code: "backup_newer_postgres",
						error: "archive 1.16 needs a newer client",
						server_major: 16,
						archive_version: "1.16",
					},
					{ status: 400 },
				),
			),
		);
		const user = userEvent.setup();
		renderCard();

		await user.upload(
			screen.getByLabelText(tr("settings.backup.selectBackupFile")),
			new File(["PGDMP"], "backup.dump", { type: "application/octet-stream" }),
		);
		await user.type(
			await screen.findByLabelText(
				tr("components.restoreConfirmModal.confirmWithAdminToken"),
			),
			"test-admin-token",
		);
		await user.click(
			screen.getByRole("button", {
				name: tr("components.restoreConfirmModal.restoreDatabase"),
			}),
		);
		// No signature pasted: the request only goes out after "Restore anyway".
		await user.click(
			screen.getByRole("button", {
				name: tr("components.restoreConfirmModal.restoreAnyway"),
			}),
		);

		expect(
			await screen.findByText(
				tr("settings.backup.restoreFailed", {
					message: tr("settings.backup.errors.newerPostgresKnown", {
						server: 16,
						archive: "1.16",
					}),
				}),
			),
		).toBeInTheDocument();
	});
});
