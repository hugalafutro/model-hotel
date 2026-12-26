import { useQuery } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import {
	Activity,
	AlertTriangle,
	ArrowUpRight,
	Clock,
	DollarSign,
	Gauge as GaugeIcon,
	Hash,
	LayoutDashboard,
	RefreshCw,
	ShieldAlert,
	Timer,
} from "@/lib/icons";
import { api } from "../api/client";
import { ErrorCallout } from "../components/ErrorCallout";
import { FilterDropdown } from "../components/FilterDropdown";
import { LoadingSpinner } from "../components/LoadingSpinner";
import { PageHeader } from "../components/PageHeader";
import { useIdentity } from "../context/IdentityContext";
import { formatCompact, formatLatency, formatSpend } from "../utils/format";
import { Gauge } from "./Dashboard/Gauge";
import { GaugeModal } from "./Dashboard/GaugeModal";
import { PostgresSupportNotice } from "./Dashboard/PostgresSupportNotice";
import { ProviderDoughnut } from "./Dashboard/ProviderDoughnut";
import { ProviderLatencyPanel } from "./Dashboard/ProviderLatencyPanel";
import { StatCardsRow } from "./Dashboard/StatCardsRow";
import { TimeSeriesChart } from "./Dashboard/TimeSeriesChart";
import { MetricToggle, RangeToggle } from "./Dashboard/ToggleGroup";
import { TokenSplitBar } from "./Dashboard/TokenSplitBar";
import type { MetricType } from "./Dashboard/types";
import { UsageBarPanel } from "./Dashboard/UsageBarPanel";
import { useDashboard } from "./Dashboard/useDashboard";
import { ModelDetailModal } from "./Models/ModelDetailModal";

/* =====================================================
   DASHBOARD
   ===================================================== */
export function Dashboard() {
	const { t } = useTranslation();
	// Owner filter is admin-only: non-admins are already server-scoped to
	// their own keys.
	const { isAdmin } = useIdentity();
	const { data: ownerOptions } = useQuery({
		queryKey: ["users"],
		queryFn: () => api.users.list(),
		enabled: isAdmin,
		staleTime: 60_000,
	});
	const {
		// Global state
		globalRange,
		setGlobalRange,
		globalMetric,
		setGlobalMetric,
		excludeDeleted,
		setExcludeDeleted,
		ownerUserID,
		setOwnerUserID,

		// Per-section state
		requestsChartRange,
		setRequestsChartRange,
		tokensChartRange,
		setTokensChartRange,
		leftChartMetric,
		setLeftChartMetric,
		rightChartMetric,
		setRightChartMetric,
		doughnutRange,
		setDoughnutRange,
		doughnutMetric,
		setDoughnutMetric,
		tokenRange,
		setTokenRange,
		modelsRange,
		setModelsRange,
		modelsMetric,
		setModelsMetric,
		latencyRange,
		setLatencyRange,
		virtualKeysRange,
		setVirtualKeysRange,
		virtualKeysMetric,
		setVirtualKeysMetric,

		// Modal state
		overheadModalOpen,
		setOverheadModalOpen,
		errorModalOpen,
		setErrorModalOpen,
		latencyModalOpen,
		setLatencyModalOpen,
		ttftModalOpen,
		setTtftModalOpen,
		rateLimitModalOpen,
		setRateLimitModalOpen,
		requestsModalOpen,
		setRequestsModalOpen,
		tokensModalOpen,
		setTokensModalOpen,
		detailModel,
		setDetailModel,

		// Refresh state
		isRefreshing,

		// Loading states
		statsLoading,
		modelsLoading,
		providersLoading,
		tsDataLoading,
		tokenTsDataLoading,
		provDistLoading,
		modelsUsageLoading,
		latencyStatsLoading,
		vkeysUsageLoading,
		tokenStatsLoading,

		// Error states
		statsError,

		// Query data
		stats,
		models,
		providers,
		provDist,
		tokenStats,

		// Handlers
		handleRefresh,
		handleModelClick,

		// Computed values
		hideManualRefresh,
		totalTokens,
		rangeLabel,
		gaugeRequestCount,
		acData,
		tokenAcData,
		byModel,
		byProviderLatency,
		byVK,
		accents,
	} = useDashboard();

	if (!stats && statsLoading) {
		return <LoadingSpinner />;
	}

	if (!stats && statsError) {
		return (
			<div className="space-y-6 pb-8">
				<div>
					<h1 className="text-2xl font-bold text-(--text-primary)">
						{t("dashboard.title")}
					</h1>
					<p className="text-gray-400">{t("dashboard.description")}</p>
				</div>
				<ErrorCallout>
					{t("dashboard.failedToLoadGaugeStats")}: {statsError.message}
				</ErrorCallout>
			</div>
		);
	}

	// Each time-series chart picks its own metric; the other chart's metric is
	// withheld from its toggle so the pair never shows the same thing twice.
	// Spend rides the token time series (the same buckets carry cost_usd), so
	// tokens and spend share one range.
	const chartFor = (
		metric: MetricType,
		onMetricChange: (m: MetricType) => void,
		exclude: MetricType,
	) => {
		const toggle = {
			metricType: metric,
			onMetricTypeChange: onMetricChange,
			excludeMetricType: exclude,
		};
		if (metric === "requests") {
			return (
				<TimeSeriesChart
					key="total"
					data={acData}
					range={requestsChartRange}
					onRangeChange={setRequestsChartRange}
					metric={t("dashboard.metricRequests")}
					icon={Activity}
					color={accents.requests}
					label={t("dashboard.label.requests")}
					dataKey="total"
					loading={tsDataLoading}
					{...toggle}
				/>
			);
		}
		if (metric === "cost") {
			return (
				<TimeSeriesChart
					key="spend"
					data={tokenAcData}
					range={tokensChartRange}
					onRangeChange={setTokensChartRange}
					metric={t("dashboard.metricSpend")}
					icon={DollarSign}
					color={accents.spend}
					label={t("dashboard.label.spend")}
					dataKey="cost_usd"
					allowDecimals
					formatValue={formatSpend}
					loading={tokenTsDataLoading}
					{...toggle}
				/>
			);
		}
		return (
			<TimeSeriesChart
				key="tokens"
				data={tokenAcData}
				range={tokensChartRange}
				onRangeChange={setTokensChartRange}
				metric={t("dashboard.metricTokens")}
				icon={Hash}
				color={accents.tokens}
				label={t("dashboard.label.tokens")}
				dataKey="tokens"
				overlayDataKey="tokens_cache_hit"
				overlayColor="var(--accent)"
				overlayLabel={t("dashboard.chart.cacheHit")}
				loading={tokenTsDataLoading}
				{...toggle}
			/>
		);
	};

	return (
		<div className="space-y-6 pb-8">
			{/* Page header */}
			<PageHeader
				icon={LayoutDashboard}
				title={t("dashboard.title")}
				description={t("dashboard.description")}
				badge={
					<>
						<button
							type="button"
							onClick={() => setExcludeDeleted(!excludeDeleted)}
							title={
								excludeDeleted
									? t("dashboard.activeKeysOnly")
									: t("dashboard.allKeys")
							}
							aria-label={t("dashboard.toggleKeyFilter")}
							className={`ui-badge flex items-center gap-1 px-1.5 py-px leading-[1.6] text-[10px] font-semibold transition-colors ${
								excludeDeleted
									? "ui-badge-warning hover:brightness-125"
									: "ui-badge-success hover:brightness-125"
							}`}
						>
							<span className="badge-text">
								{excludeDeleted
									? t("dashboard.activeKeysOnly")
									: t("dashboard.allKeys")}
							</span>
						</button>
						<div className="flex items-center gap-1 ml-1.5">
							<RangeToggle value={globalRange} onChange={setGlobalRange} />
							<MetricToggle value={globalMetric} onChange={setGlobalMetric} />
							{isAdmin && (ownerOptions?.length ?? 0) > 0 && (
								<FilterDropdown
									variant="compact"
									value={ownerUserID}
									onChange={setOwnerUserID}
									placeholder={t("logs.filters.owner")}
									allLabel={t("logs.filters.allOwners")}
									options={(ownerOptions ?? []).map((u) => ({
										value: u.id,
										label: u.username,
									}))}
									className="max-w-32"
								/>
							)}
						</div>
						{!hideManualRefresh && (
							<button
								type="button"
								onClick={handleRefresh}
								disabled={isRefreshing}
								title={
									isRefreshing
										? t("dashboard.refreshing")
										: t("dashboard.refresh")
								}
								aria-label={t("dashboard.refresh")}
								className="ui-icon-btn p-1.5 rounded-md"
							>
								<RefreshCw
									size={16}
									className={isRefreshing ? "animate-spin" : ""}
								/>
							</button>
						)}
					</>
				}
				actions={
					<div className="flex gap-4">
						{statsLoading ? (
							<div className="flex items-center justify-center gap-2 py-4 text-sm text-(--text-muted)">
								{t("dashboard.loadingGauges")}
							</div>
						) : statsError ? (
							<div className="flex items-center justify-center gap-2 py-4 text-sm text-red-400">
								<AlertTriangle size={14} />{" "}
								<span>{t("dashboard.gaugeLoadFailed")}</span>
							</div>
						) : (
							<>
								<Gauge
									label={t("dashboard.chart.requestsOver", {
										range: rangeLabel,
									})}
									value={gaugeRequestCount}
									decimals={0}
									suffix=""
									color={accents.requests}
									onClick={() => setRequestsModalOpen(true)}
									tooltip={t("dashboard.gauge.viewRequestHistory")}
									maxScale={Math.max(100, gaugeRequestCount * 1.2)}
									formatValue={formatCompact}
								/>
								<Gauge
									label={t("dashboard.chart.avgTtftOver", {
										range: rangeLabel,
									})}
									value={stats?.avg_ttft_ms || 0}
									decimals={1}
									suffix=""
									color={accents.latency}
									onClick={() => setTtftModalOpen(true)}
									tooltip={t("dashboard.gauge.viewTtftHistory")}
									maxScale={Math.max(1000, (stats?.avg_ttft_ms || 0) * 1.5)}
									formatValue={formatLatency}
								/>
								<Gauge
									label={t("dashboard.chart.avgOverheadOver", {
										range: rangeLabel,
									})}
									value={stats?.avg_overhead_ms || 0}
									decimals={1}
									suffix="ms"
									color={accents.overhead}
									onClick={() => setOverheadModalOpen(true)}
									tooltip={t("dashboard.gauge.viewOverheadHistory")}
									maxScale={Math.max(100, (stats?.avg_overhead_ms || 0) * 1.5)}
								/>
								<Gauge
									label={t("dashboard.chart.rateLimitHitsOver", {
										range: rangeLabel,
									})}
									value={stats?.rate_limit_hits || 0}
									decimals={0}
									suffix=""
									color={accents.rateLimit}
									onClick={() => setRateLimitModalOpen(true)}
									tooltip={t("dashboard.gauge.viewRateLimitHistory")}
									maxScale={Math.max(10, (stats?.rate_limit_hits || 0) * 1.5)}
									formatValue={formatCompact}
								/>
								<Gauge
									label={t("dashboard.chart.errorRateOver", {
										range: rangeLabel,
									})}
									value={(stats?.error_rate || 0) * 100}
									decimals={1}
									suffix="%"
									color={accents.errors}
									onClick={() => setErrorModalOpen(true)}
									tooltip={t("dashboard.gauge.viewErrorRateHistory")}
								/>
							</>
						)}
					</div>
				}
			/>
			<PostgresSupportNotice />
			<StatCardsRow
				globalMetric={globalMetric}
				rangeLabel={rangeLabel}
				gaugeRequestCount={gaugeRequestCount}
				totalTokens={totalTokens}
				accents={accents}
				stats={stats}
				models={models}
				providers={providers}
				modelsLoading={modelsLoading}
				providersLoading={providersLoading}
				setRequestsModalOpen={setRequestsModalOpen}
				setErrorModalOpen={setErrorModalOpen}
				setLatencyModalOpen={setLatencyModalOpen}
				setTokensModalOpen={setTokensModalOpen}
			/>

			{/* Time-series charts row: the header metric lands on the left */}
			<div className="grid grid-cols-1 lg:grid-cols-2 gap-6">
				{chartFor(leftChartMetric, setLeftChartMetric, rightChartMetric)}
				{chartFor(rightChartMetric, setRightChartMetric, leftChartMetric)}
			</div>

			{/* Charts row: doughnut + token split */}
			<div className="grid grid-cols-1 lg:grid-cols-2 gap-6">
				<ProviderDoughnut
					items={provDist?.items || []}
					range={doughnutRange}
					onRangeChange={setDoughnutRange}
					metric={doughnutMetric}
					onMetricChange={setDoughnutMetric}
					loading={provDistLoading}
				/>
				<TokenSplitBar
					prompt={tokenStats?.total_tokens_prompt || 0}
					completion={tokenStats?.total_tokens_completion || 0}
					cacheHit={tokenStats?.total_tokens_cache_hit || 0}
					total={
						(tokenStats?.total_tokens_prompt || 0) +
						(tokenStats?.total_tokens_completion || 0)
					}
					range={tokenRange}
					onRangeChange={setTokenRange}
					loading={tokenStatsLoading}
				/>
			</div>

			{/* Bottom row: three usage panels with horizontal bars */}
			<div className="grid grid-cols-1 lg:grid-cols-3 gap-6">
				<UsageBarPanel
					title={t("models.page_title_other")}
					icon={ArrowUpRight}
					entries={byModel}
					range={modelsRange}
					onRangeChange={setModelsRange}
					metric={modelsMetric}
					onMetricChange={setModelsMetric}
					loading={modelsUsageLoading}
					onEntryClick={handleModelClick}
				/>
				<ProviderLatencyPanel
					title={t("dashboard.providerLatency.title")}
					icon={Timer}
					entries={byProviderLatency}
					range={latencyRange}
					onRangeChange={setLatencyRange}
					loading={latencyStatsLoading}
				/>
				<UsageBarPanel
					title={t("virtualkeys.title.plural")}
					icon={ArrowUpRight}
					entries={byVK}
					range={virtualKeysRange}
					onRangeChange={setVirtualKeysRange}
					metric={virtualKeysMetric}
					onMetricChange={setVirtualKeysMetric}
					loading={vkeysUsageLoading}
				/>
			</div>

			<GaugeModal
				open={overheadModalOpen}
				onClose={() => setOverheadModalOpen(false)}
				title={t("dashboard.modal.avgOverhead")}
				metric={t("dashboard.gauge.modal.overheadMetric")}
				icon={Clock}
				color={accents.overhead}
				dataKey="overhead_ms"
				label={t("dashboard.gauge.modal.overheadLabel")}
			/>
			<GaugeModal
				open={errorModalOpen}
				onClose={() => setErrorModalOpen(false)}
				title={t("dashboard.modal.errorRate")}
				metric={t("dashboard.metricErrors")}
				icon={AlertTriangle}
				color={accents.errors}
				dataKey="errors"
				label={t("dashboard.label.errors")}
			/>
			<GaugeModal
				open={latencyModalOpen}
				onClose={() => setLatencyModalOpen(false)}
				title={t("dashboard.modal.avgDuration")}
				metric={t("dashboard.gauge.modal.durationMetric")}
				icon={Timer}
				color={accents.latency}
				dataKey="latency"
				label={t("dashboard.label.seconds")}
			/>
			<GaugeModal
				open={requestsModalOpen}
				onClose={() => setRequestsModalOpen(false)}
				title={t("dashboard.modal.requests")}
				metric={t("dashboard.gauge.modal.requestsMetric")}
				icon={Activity}
				color={accents.requests}
				dataKey="total"
				label={t("dashboard.gauge.modal.requestsLabel")}
				allowDecimals={false}
			/>
			<GaugeModal
				open={ttftModalOpen}
				onClose={() => setTtftModalOpen(false)}
				title={t("dashboard.modal.avgTtft")}
				metric={t("dashboard.gauge.modal.ttftMetric")}
				icon={GaugeIcon}
				color={accents.latency}
				dataKey="avg_ttft_ms"
				label={t("dashboard.label.seconds")}
				scale={0.001}
			/>
			<GaugeModal
				open={rateLimitModalOpen}
				onClose={() => setRateLimitModalOpen(false)}
				title={t("dashboard.modal.rateLimitHits")}
				metric={t("dashboard.gauge.modal.rateLimitHitsMetric")}
				icon={ShieldAlert}
				color={accents.rateLimit}
				dataKey="rate_limit_hits"
				label={t("dashboard.gauge.modal.rateLimitHitsLabel")}
				allowDecimals={false}
			/>
			<GaugeModal
				open={tokensModalOpen}
				onClose={() => setTokensModalOpen(false)}
				title={t("dashboard.modal.avgTokens")}
				metric={t("dashboard.gauge.modal.tokensMetric")}
				icon={Hash}
				color={accents.tokens}
				dataKey="tokens"
				label={t("dashboard.gauge.modal.tokensLabel")}
				allowDecimals={false}
				overlayDataKey="tokens_cache_hit"
				overlayColor="var(--accent)"
				overlayLabel={t("dashboard.chart.cacheHit")}
			/>

			{detailModel && (
				<ModelDetailModal
					model={detailModel}
					onClose={() => setDetailModel(null)}
					zIndex="z-60"
				/>
			)}
		</div>
	);
}
