import { useQuery } from "@tanstack/react-query";
import { screen, within } from "@testing-library/react";
import { HttpResponse, http } from "msw";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { api } from "../../../api/client";
import {
	IdentityProvider,
	useIdentity,
} from "../../../context/IdentityContext";
import i18n from "../../../i18n";
import { mockSystemStats } from "../../../test/mocks/data";
import { server } from "../../../test/mocks/server";
import { renderWithProviders } from "../../../test/utils";
import { formatDateOnly } from "../../../utils/format";
import { PostgresSupportNotice } from "../PostgresSupportNotice";

const DISMISSED_KEY = "postgres16NoticeDismissed";
const GUIDE_URL =
	"https://github.com/hugalafutro/model-hotel/wiki/Upgrading-PostgreSQL";

function serveSystemDb(db: Record<string, unknown>) {
	server.use(
		http.get("/api/system", () =>
			HttpResponse.json({
				...mockSystemStats,
				db: { ...mockSystemStats.db, ...db },
			}),
		),
	);
}

// Renders once the system query and the caller's identity have both settled,
// in the same commit as the notice, so a "hidden" assertion made after it
// appears sees the notice's final decision rather than its loading state.
function Ready() {
	const { data } = useQuery({
		queryKey: ["system"],
		queryFn: () => api.system.get(),
	});
	const { isLoading } = useIdentity();
	return data && !isLoading ? <span data-testid="ready" /> : null;
}

function renderNotice({ withIdentity = false } = {}) {
	const tree = (
		<>
			<PostgresSupportNotice />
			<Ready />
		</>
	);
	return renderWithProviders(
		withIdentity ? <IdentityProvider>{tree}</IdentityProvider> : tree,
	);
}

async function expectHidden() {
	await screen.findByTestId("ready");
	expect(screen.queryByTestId("pg16-notice")).toBeNull();
}

describe("PostgresSupportNotice", () => {
	beforeEach(() => localStorage.removeItem(DISMISSED_KEY));
	afterEach(() => localStorage.removeItem(DISMISSED_KEY));

	it("tells an admin on PostgreSQL 16 the end-of-support date and links the guide", async () => {
		serveSystemDb({ server_version: "16.13", server_version_num: 160013 });
		renderNotice();

		const notice = await screen.findByTestId("pg16-notice");
		expect(notice).toHaveClass("ui-callout", "ui-callout-info");
		expect(notice).toHaveTextContent(formatDateOnly("2028-11-09"));
		const link = within(notice).getByRole("link");
		expect(link).toHaveAttribute("href", GUIDE_URL);
		expect(link).toHaveAttribute("target", "_blank");
		expect(link).toHaveAttribute("rel", "noopener noreferrer");
		expect(link).toHaveTextContent("PostgreSQL");
	});

	it("shows on the first PostgreSQL 16 release, 16.0", async () => {
		serveSystemDb({ server_version: "16.0", server_version_num: 160000 });
		renderNotice();
		expect(await screen.findByTestId("pg16-notice")).toBeInTheDocument();
	});

	it.each([
		["17", 170000],
		["18", 180007],
		["15", 150000],
		["just below 16", 159999],
	])("stays hidden on PostgreSQL %s", async (_major, num) => {
		serveSystemDb({ server_version_num: num });
		renderNotice();
		await expectHidden();
	});

	it("stays hidden when the server reports no version", async () => {
		serveSystemDb({});
		renderNotice();
		await expectHidden();
	});

	it("stays hidden for a signed-in user who is not an admin", async () => {
		serveSystemDb({ server_version_num: 160013 });
		server.use(
			http.get("/api/auth/me", () =>
				HttpResponse.json({ username: "bob", role: "user", grants: [] }),
			),
		);
		renderNotice({ withIdentity: true });
		await expectHidden();
	});

	it("shows for an admin resolved through the identity provider", async () => {
		serveSystemDb({ server_version_num: 160013 });
		renderNotice({ withIdentity: true });
		await screen.findByTestId("ready");
		expect(screen.getByTestId("pg16-notice")).toBeInTheDocument();
	});

	it("hides on dismiss and stays hidden on a later render", async () => {
		serveSystemDb({ server_version_num: 160013 });
		const first = renderNotice();
		await screen.findByTestId("pg16-notice");

		await first.user.click(
			screen.getByRole("button", {
				name: i18n.t("dashboard.pg16Notice.dismiss"),
			}),
		);
		expect(screen.queryByTestId("pg16-notice")).toBeNull();
		expect(localStorage.getItem(DISMISSED_KEY)).toBe("true");
		first.unmount();

		renderNotice();
		await expectHidden();
	});
});
