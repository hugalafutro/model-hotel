import { describe, expect, it } from "vitest";
import { ApiError } from "../../../api/client";
import { backupErrorMessage } from "../backupError";

// Echoes the key and its values, so each case pins which message was chosen
// and what it was given without booting i18next.
const t = (key: string, opts: Record<string, string | number>) =>
	`${key} ${JSON.stringify(opts)}`;

function coded(code: string, details: Record<string, unknown>) {
	return new ApiError("raw", 412, code, { code, ...details });
}

describe("backupErrorMessage", () => {
	it("names the server major and the clients the image carries", () => {
		const err = coded("backup_no_usable_client", {
			server_major: 19,
			client_majors: [16, 18],
		});
		expect(backupErrorMessage(err, t)).toBe(
			'settings.backup.errors.noUsableClient {"server":19,"clients":"16, 18"}',
		);
	});

	it("says no client is installed when the list is empty", () => {
		const err = coded("backup_no_usable_client", {
			server_major: 18,
			client_majors: [],
		});
		expect(backupErrorMessage(err, t)).toBe(
			'settings.backup.errors.noClientInstalled {"server":18}',
		);
	});

	it("says the server version is unknown when server_major is 0", () => {
		const err = coded("backup_no_usable_client", {
			server_major: 0,
			client_majors: [16, 18],
		});
		expect(backupErrorMessage(err, t)).toBe(
			'settings.backup.errors.serverVersionUnknown {"clients":"16, 18"}',
		);
	});

	it("covers an unknown server with no client installed", () => {
		const err = coded("backup_no_usable_client", {
			server_major: 0,
			client_majors: [],
		});
		expect(backupErrorMessage(err, t)).toBe(
			"settings.backup.errors.serverVersionUnknownNoClient {}",
		);
	});

	it("names the archive format and the server for a too-new dump", () => {
		const err = coded("backup_newer_postgres", {
			server_major: 16,
			archive_version: "1.16",
		});
		expect(backupErrorMessage(err, t)).toBe(
			'settings.backup.errors.newerPostgresKnown {"server":16,"archive":"1.16"}',
		);
	});

	it("words a too-new dump without a server major", () => {
		const err = coded("backup_newer_postgres", {
			server_major: 0,
			archive_version: "1.16",
		});
		expect(backupErrorMessage(err, t)).toBe(
			'settings.backup.errors.newerPostgresUnknown {"archive":"1.16"}',
		);
	});

	it("returns null for any other failure", () => {
		expect(backupErrorMessage(coded("something_else", {}), t)).toBeNull();
		expect(backupErrorMessage(new ApiError("raw", 500), t)).toBeNull();
		expect(backupErrorMessage(new Error("boom"), t)).toBeNull();
	});
});
