import { ApiError } from "../../api/client";

/**
 * The `t` the backup messages need: a key with values. Typed structurally so
 * i18next's own `t` passes straight in.
 */
type BackupTranslator = (
	key: string,
	opts: Record<string, string | number>,
) => string;

/**
 * Phrases a coded backup or restore refusal in the operator's language: no
 * bundled PostgreSQL client fits the server, or the uploaded dump was written
 * by a newer pg_dump than the chosen client can read. A server_major of 0 means
 * the server version could not be read. Returns null for any other error, so
 * callers fall back to the raw message.
 */
export function backupErrorMessage(
	err: unknown,
	t: BackupTranslator,
): string | null {
	if (!(err instanceof ApiError)) return null;
	const rawMajor = err.details?.server_major;
	const server =
		typeof rawMajor === "number" && rawMajor > 0 ? rawMajor : undefined;
	switch (err.code) {
		case "backup_no_usable_client": {
			const raw = err.details?.client_majors;
			const clients = Array.isArray(raw)
				? raw.filter((m) => typeof m === "number").join(", ")
				: "";
			if (server && clients)
				return t("settings.backup.errors.noUsableClient", { server, clients });
			if (server)
				return t("settings.backup.errors.noClientInstalled", { server });
			if (clients)
				return t("settings.backup.errors.serverVersionUnknown", { clients });
			return t("settings.backup.errors.serverVersionUnknownNoClient", {});
		}
		case "backup_newer_postgres": {
			const raw = err.details?.archive_version;
			const archive = typeof raw === "string" ? raw : "";
			return server
				? t("settings.backup.errors.newerPostgresKnown", { server, archive })
				: t("settings.backup.errors.newerPostgresUnknown", { archive });
		}
		default:
			return null;
	}
}
