import { useQuery } from "@tanstack/react-query";
import { Trans, useTranslation } from "react-i18next";
import { X } from "@/lib/icons";
import { api } from "../../api/client";
import { useIdentity } from "../../context/IdentityContext";
import { storedBool, useLocalStorage } from "../../hooks/useLocalStorage";
import { formatDateOnly } from "../../utils/format";

const POSTGRES_UPGRADE_GUIDE_URL =
	"https://github.com/hugalafutro/model-hotel/wiki/Upgrading-PostgreSQL";
const POSTGRES_16_END_OF_LIFE = "2028-11-09";
const POSTGRES_16_NOTICE_DISMISSED_KEY = "postgres16NoticeDismissed";

/**
 * Tells an admin whose database server runs PostgreSQL 16 how long 16 stays
 * supported and where the upgrade guide is. Reads the sidebar's shared system
 * query, so it adds no request. Dismissal lasts for this browser only.
 */
export function PostgresSupportNotice() {
	const { t } = useTranslation();
	const { isAdmin } = useIdentity();
	const [dismissed, setDismissed] = useLocalStorage(
		POSTGRES_16_NOTICE_DISMISSED_KEY,
		false,
		{ deserialize: storedBool },
	);
	const { data: system } = useQuery({
		queryKey: ["system"],
		queryFn: () => api.system.get(),
		staleTime: 3000,
		retry: 1,
	});
	const num = system?.db?.server_version_num;
	if (!isAdmin || dismissed || num === undefined) return null;
	if (num < 160000 || num >= 170000) return null;

	const label = t("dashboard.pg16Notice.dismiss");
	return (
		<div
			className="ui-callout ui-callout-info flex items-start gap-3"
			data-testid="pg16-notice"
		>
			<p className="flex-1">
				<Trans
					i18nKey="dashboard.pg16Notice.message"
					values={{ date: formatDateOnly(POSTGRES_16_END_OF_LIFE) }}
					components={{
						guide: (
							// biome-ignore lint/a11y/useAnchorContent: Trans fills the link text from the locale string
							<a
								href={POSTGRES_UPGRADE_GUIDE_URL}
								target="_blank"
								rel="noopener noreferrer"
							/>
						),
					}}
				/>
			</p>
			<button
				type="button"
				className="ui-btn ui-btn-secondary ui-btn-icon shrink-0"
				title={label}
				aria-label={label}
				onClick={() => setDismissed(true)}
			>
				<X size={14} />
			</button>
		</div>
	);
}
