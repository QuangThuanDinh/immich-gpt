import React, { useState } from "react";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import {
  getImmichSettings, getAssetCount, getJobs,
  getAlbums, startSyncJob, startRoutingClassify, clearTerminalJobs,
  listRoutingPlans, listRoutingNodes,
  listWorkflowSchedules, createWorkflowSchedule, updateWorkflowSchedule,
  deleteWorkflowSchedule,
} from "../services/api";
import type {
  SyncMode, SyncScope, ImmichAlbum, RoutingNode, RoutingPlan, JobRun,
  WorkflowSchedule,
} from "../types";
import JobProgressBar from "../components/JobProgressBar";
import JobDetail from "../components/JobDetail";
import MobileSidebarToggle from "../components/MobileSidebarToggle";
import RunRoutingButton from "../components/RunRoutingButton";
import RunSyncButton from "../components/RunSyncButton";
import { usePageVisible } from "../hooks/usePageVisible";
import {
  Database, Play, RefreshCw, AlertTriangle, CheckCircle,
  Star, FolderOpen, ChevronDown, ChevronUp, Trash2, Layers,
  Network, GitBranch, CalendarClock, Pause,
} from "lucide-react";
import styles from "./Dashboard.module.css";

function StatCard({ label, value, color = "var(--text-primary)", icon, to, warning = false }: {
  label: string;
  value: string | number;
  color?: string;
  icon?: React.ReactNode;
  to: string;
  warning?: boolean;
}) {
  return (
    <Link
      to={to}
      className={[styles.statCard, warning ? styles.statCardWarning : ""].join(" ")}
      onMouseDown={(event) => event.preventDefault()}
    >
      <div className={styles.statCardHeader}>
        {icon}
        <span className={styles.statLabel}>{label}</span>
      </div>
      <div className={styles.statValue} style={{ color }}>{value}</div>
    </Link>
  );
}

const SCOPE_OPTIONS: { value: SyncScope; label: string; desc: string; icon: React.ReactNode }[] = [
  { value: "all",       label: "All Photos & Videos", desc: "Every asset in your Immich library",        icon: <RefreshCw size={14} /> },
  { value: "favorites", label: "Favourites Only",      desc: "Assets you have marked as favourite",      icon: <Star size={14} /> },
  { value: "albums",    label: "Specific Albums",      desc: "Choose one or more albums",                icon: <FolderOpen size={14} /> },
];

type WorkflowMode = "sync" | "sync_route" | "route" | "recurring";
const recurringHours = Array.from(
  { length: 24 },
  (_, hour) => {
    const value = `${String(hour).padStart(2, "0")}:00`;
    const period = hour < 12 ? "AM" : "PM";
    return {
      value,
      label: `${hour % 12 || 12}:00 ${period}`,
    };
  },
);

function formatRecurringHour(value: string) {
  return recurringHours.find((hour) => hour.value === value)?.label ?? value;
}

function WorkflowPanel({
  onSync, onRoute, isLoading, disabled,
}: {
  onSync: (
    scope: SyncScope,
    albumIds: string[] | undefined,
    runRoutingAfter: boolean,
    syncMode: SyncMode,
  ) => void;
  onRoute: (force: boolean) => void;
  isLoading: boolean;
  disabled: boolean;
}) {
  const [scope, setScope] = useState<SyncScope>("all");
  const [selectedAlbumIds, setSelectedAlbumIds] = useState<Set<string>>(new Set());
  const [albumsExpanded, setAlbumsExpanded] = useState(false);
  const [albumSearch, setAlbumSearch] = useState("");
  const [workflowMode, setWorkflowMode] = useState<WorkflowMode>("sync_route");
  const [recurringTime, setRecurringTime] = useState("02:00");
  const [focusedRecurringId, setFocusedRecurringId] = useState<string | null>(null);
  const recurringItemRefs = React.useRef(new Map<string, HTMLDivElement>());
  const recurringActionRefs = React.useRef(new Map<string, Array<HTMLButtonElement | null>>());
  const queryClient = useQueryClient();

  const { data: albums = [] } = useQuery<ImmichAlbum[]>({
    queryKey: ["albums"],
    queryFn: getAlbums,
    enabled: scope === "albums",
  });
  const { data: recurringTriggers = [] } = useQuery<WorkflowSchedule[]>({
    queryKey: ["workflow-schedules"],
    queryFn: listWorkflowSchedules,
  });
  const createSchedule = useMutation({
    mutationFn: () => createWorkflowSchedule({
      daily_time: recurringTime,
      timezone: Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC",
    }),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["workflow-schedules"] }),
  });
  const updateSchedule = useMutation({
    mutationFn: (schedule: WorkflowSchedule) => (
      updateWorkflowSchedule(schedule.id, !schedule.enabled)
    ),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["workflow-schedules"] }),
  });
  const deleteSchedule = useMutation({
    mutationFn: (scheduleId: string) => deleteWorkflowSchedule(scheduleId),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ["workflow-schedules"] }),
  });

  const filtered = albums.filter((a) => a.albumName.toLowerCase().includes(albumSearch.toLowerCase()));

  const toggle = (id: string) => setSelectedAlbumIds((prev) => {
    const next = new Set(prev);
    if (next.has(id)) { next.delete(id); } else { next.add(id); }
    return next;
  });

  const scopeValid = scope !== "albums" || selectedAlbumIds.size > 0;
  const canRun = !disabled && !isLoading && (workflowMode === "route" || scopeValid);

  const WORKFLOW_OPTIONS: { value: WorkflowMode; label: string; desc: string; icon: React.ReactNode }[] = [
    {
      value: "sync",
      label: "Sync Only",
      desc: "Pull new or changed assets from Immich. Unchanged assets are skipped.",
      icon: <RefreshCw size={14} />,
    },
    {
      value: "sync_route",
      label: "Sync + Route",
      desc: "Quick Sync newly uploaded assets, then route only those new photos.",
      icon: <Layers size={14} />,
    },
    {
      value: "route",
      label: "Route Only",
      desc: "Run routing classification on assets already synced. No new assets are pulled from Immich.",
      icon: <Play size={14} />,
    },
    {
      value: "recurring",
      label: "Recurring",
      desc: "Schedule Quick Sync + Route for new assets and automatically approve the resulting routing plan.",
      icon: <CalendarClock size={14} />,
    },
  ];

  function handleRun(syncMode: SyncMode = "normal") {
    if (workflowMode === "route") {
      onRoute(false);
    } else {
      onSync(
        scope,
        scope === "albums" ? Array.from(selectedAlbumIds) : undefined,
        workflowMode === "sync_route",
        syncMode,
      );
    }
  }

  const showScopeSelector = workflowMode === "sync" || workflowMode === "sync_route";
  const recurringTimeExists = recurringTriggers.some(
    (trigger) => trigger.daily_time === recurringTime,
  );
  const activeRecurringId = recurringTriggers.some((trigger) => trigger.id === focusedRecurringId)
    ? focusedRecurringId
    : recurringTriggers[0]?.id;

  function addRecurringTrigger() {
    if (recurringTimeExists) return;
    createSchedule.mutate();
  }

  function toggleRecurringTrigger(schedule: WorkflowSchedule) {
    updateSchedule.mutate(schedule);
  }

  function removeRecurringTrigger(id: string) {
    deleteSchedule.mutate(id);
  }

  function focusRecurringTrigger(trigger: WorkflowSchedule) {
    setFocusedRecurringId(trigger.id);
    recurringItemRefs.current.get(trigger.id)?.focus();
  }

  function handleRecurringKeyDown(
    event: React.KeyboardEvent<HTMLDivElement>,
    triggerIndex: number,
  ) {
    let nextIndex: number | null = null;
    if (event.key === "ArrowDown") nextIndex = (triggerIndex + 1) % recurringTriggers.length;
    if (event.key === "ArrowUp") nextIndex = (triggerIndex - 1 + recurringTriggers.length) % recurringTriggers.length;
    if (event.key === "Home") nextIndex = 0;
    if (event.key === "End") nextIndex = recurringTriggers.length - 1;

    if (nextIndex !== null) {
      event.preventDefault();
      focusRecurringTrigger(recurringTriggers[nextIndex]);
      return;
    }

    const actionRefs = recurringActionRefs.current.get(recurringTriggers[triggerIndex].id) ?? [];
    if (event.key === "ArrowRight") {
      event.preventDefault();
      actionRefs[0]?.focus();
    } else if (event.key === "ArrowLeft") {
      event.preventDefault();
      actionRefs[actionRefs.length - 1]?.focus();
    }
  }

  function handleRecurringActionKeyDown(
    event: React.KeyboardEvent<HTMLButtonElement>,
    triggerIndex: number,
    actionIndex: number,
  ) {
    const trigger = recurringTriggers[triggerIndex];
    const actionRefs = recurringActionRefs.current.get(trigger.id) ?? [];

    if (event.key === "ArrowUp" || event.key === "ArrowDown") {
      event.preventDefault();
      focusRecurringTrigger(trigger);
      return;
    }

    if (event.key === "ArrowLeft") {
      event.preventDefault();
      if (actionIndex === 0) {
        focusRecurringTrigger(trigger);
      } else {
        actionRefs[actionIndex - 1]?.focus();
      }
      return;
    }

    if (event.key === "ArrowRight") {
      event.preventDefault();
      if (actionIndex === actionRefs.length - 1) {
        if (triggerIndex < recurringTriggers.length - 1) {
          focusRecurringTrigger(recurringTriggers[triggerIndex + 1]);
        }
      } else {
        actionRefs[actionIndex + 1]?.focus();
      }
    }
  }

  return (
    <div className={styles.syncPanel}>
      <div className={styles.syncPanelLabel}>Run Workflow</div>

      <div className={styles.scopeRow} style={{ marginBottom: 10 }}>
        {WORKFLOW_OPTIONS.map((opt) => (
          <button
            key={opt.value}
            onClick={() => setWorkflowMode(opt.value)}
            className={[styles.scopeBtn, workflowMode === opt.value ? styles.scopeBtnActive : styles.scopeBtnInactive].join(" ")}
          >
            {opt.icon} {opt.label}
          </button>
        ))}
      </div>

      <div className={styles.scopeDesc}>
        {WORKFLOW_OPTIONS.find((o) => o.value === workflowMode)?.desc}
      </div>

      {showScopeSelector && (
        <>
          <div style={{ fontSize: "var(--text-xs)", color: "var(--text-muted)", fontWeight: 600, textTransform: "uppercase", letterSpacing: "0.05em", marginBottom: 8 }}>
            What to sync
          </div>
          <div className={styles.scopeRow}>
            {SCOPE_OPTIONS.map((opt) => (
              <button
                key={opt.value}
                onClick={() => { setScope(opt.value); if (opt.value !== "albums") setSelectedAlbumIds(new Set()); }}
                className={[styles.scopeBtn, scope === opt.value ? styles.scopeBtnActive : styles.scopeBtnInactive].join(" ")}
              >
                {opt.icon} {opt.label}
              </button>
            ))}
          </div>

          {scope === "albums" && (
            <div style={{ marginBottom: 14 }}>
              <div className={styles.albumPickerHeader} onClick={() => setAlbumsExpanded((v) => !v)}>
                <span className={styles.albumPickerHeaderText}>
                  Albums
                  {selectedAlbumIds.size > 0 && (
                    <span className={styles.albumBadge}>{selectedAlbumIds.size} selected</span>
                  )}
                </span>
                {albumsExpanded ? <ChevronUp size={13} color="var(--text-muted)" /> : <ChevronDown size={13} color="var(--text-muted)" />}
              </div>

              {albumsExpanded && (
                <div className={styles.albumList}>
                  <div className={styles.albumSearch}>
                    <input
                      type="text"
                      placeholder="Search albums…"
                      value={albumSearch}
                      onChange={(e) => setAlbumSearch(e.target.value)}
                      className={styles.albumSearchInput}
                    />
                  </div>
                  <div className={styles.albumScroll}>
                    {filtered.length === 0 ? (
                      <div className={styles.albumEmpty}>
                        {albums.length === 0 ? "No albums found" : "No matches"}
                      </div>
                    ) : filtered.map((a) => {
                      const sel = selectedAlbumIds.has(a.id);
                      return (
                        <div
                          key={a.id}
                          onClick={() => toggle(a.id)}
                          className={[styles.albumRow, sel ? styles.albumRowSelected : ""].join(" ")}
                        >
                          <div className={[styles.albumCheckbox, sel ? styles.albumCheckboxSelected : ""].join(" ")}>
                            {sel && <svg width="8" height="6" viewBox="0 0 8 6" fill="none"><path d="M1 3L3 5L7 1" stroke="white" strokeWidth="1.5" strokeLinecap="round" /></svg>}
                          </div>
                          <span className={styles.albumName}>{a.albumName}</span>
                          <span className={styles.albumCount}>{a.assetCount.toLocaleString()}</span>
                        </div>
                      );
                    })}
                  </div>
                </div>
              )}
            </div>
          )}
        </>
      )}

      {workflowMode === "recurring" ? (
        <div className={styles.recurringPanel}>
          <div className={styles.recurringForm}>
            <label className={styles.recurringField}>
              <span>Daily run time</span>
              <select
                aria-label="Recurring workflow time"
                value={recurringTime}
                onChange={(event) => setRecurringTime(event.target.value)}
                className={styles.recurringTimeInput}
              >
                {recurringHours.map((hour) => (
                  <option key={hour.value} value={hour.value}>{hour.label}</option>
                ))}
              </select>
            </label>
            <button
              type="button"
              onClick={addRecurringTrigger}
              disabled={recurringTimeExists || createSchedule.isPending}
              className={[styles.scopeBtn, recurringTimeExists ? styles.scopeBtnInactive : styles.scopeBtnActive].join(" ")}
            >
              <CalendarClock size={14} />
              {recurringTimeExists ? "Already scheduled" : "Add schedule"}
            </button>
          </div>

          <div className={styles.recurringNote}>
            Each trigger runs Quick Sync across all assets, then routes only newly synced assets.
            The resulting routing plan is automatically approved. Times use your local timezone.
          </div>
          {(createSchedule.isError || updateSchedule.isError || deleteSchedule.isError) && (
            <div role="alert" className={styles.recurringNote}>
              The recurring schedule could not be saved. Please try again.
            </div>
          )}

          <div
            role="list"
            className={styles.recurringList}
            aria-label="Recurring workflow schedules"
          >
            {recurringTriggers.length === 0 ? (
              <div className={styles.recurringEmpty}>No recurring triggers configured.</div>
            ) : recurringTriggers.map((trigger) => (
              <div
                key={trigger.id}
                ref={(element) => {
                  if (element) {
                    recurringItemRefs.current.set(trigger.id, element);
                  } else {
                    recurringItemRefs.current.delete(trigger.id);
                  }
                }}
                role="listitem"
                aria-label={`Recurring schedule at ${formatRecurringHour(trigger.daily_time)}`}
                tabIndex={trigger.id === activeRecurringId ? 0 : -1}
                className={styles.recurringItem}
                onFocus={(event) => {
                  if (event.currentTarget === event.target) setFocusedRecurringId(trigger.id);
                }}
                onKeyDown={(event) => {
                  if (event.currentTarget === event.target) {
                    handleRecurringKeyDown(event, recurringTriggers.indexOf(trigger));
                  }
                }}
              >
                <div>
                  <div className={styles.recurringItemTime}>
                    Daily at {formatRecurringHour(trigger.daily_time)}
                  </div>
                  <div className={styles.recurringItemStatus}>
                    {trigger.enabled ? "Active" : "Paused"} · Quick Sync + Route
                  </div>
                  <div className={styles.recurringBadges}>
                    <span className={styles.recurringBadge}>Recurring</span>
                    <span className={styles.recurringBadge}>Auto-approve</span>
                  </div>
                </div>
                <div className={styles.recurringActions}>
                  <button
                    ref={(element) => {
                      const refs = recurringActionRefs.current.get(trigger.id) ?? [];
                      refs[0] = element;
                      recurringActionRefs.current.set(trigger.id, refs);
                    }}
                    type="button"
                    tabIndex={-1}
                    onClick={() => toggleRecurringTrigger(trigger)}
                    onKeyDown={(event) => handleRecurringActionKeyDown(
                      event,
                      recurringTriggers.indexOf(trigger),
                      0,
                    )}
                    className={styles.recurringAction}
                  >
                    {trigger.enabled ? <Pause size={13} /> : <Play size={13} />}
                    {trigger.enabled ? "Pause" : "Resume"}
                  </button>
                  <button
                    ref={(element) => {
                      const refs = recurringActionRefs.current.get(trigger.id) ?? [];
                      refs[1] = element;
                      recurringActionRefs.current.set(trigger.id, refs);
                    }}
                    type="button"
                    tabIndex={-1}
                    onClick={() => removeRecurringTrigger(trigger.id)}
                    onKeyDown={(event) => handleRecurringActionKeyDown(
                      event,
                      recurringTriggers.indexOf(trigger),
                      1,
                    )}
                    className={styles.recurringRemove}
                    aria-label={`Remove daily schedule at ${formatRecurringHour(trigger.daily_time)}`}
                  >
                    <Trash2 size={13} />
                    Remove
                  </button>
                </div>
              </div>
            ))}
          </div>
        </div>
      ) : workflowMode === "route" ? (
        <RunRoutingButton
          label="Run Routing"
          pending={!canRun}
          onRun={onRoute}
          primary
        />
      ) : workflowMode === "sync" ? (
        <RunSyncButton
          label={isLoading ? "Starting…" : "Quick Sync"}
          pending={!canRun}
          onRun={handleRun}
        />
      ) : (
          <button
            onClick={() => handleRun("quick")}
            disabled={!canRun}
            className={[styles.scopeBtn, canRun ? styles.scopeBtnActive : styles.scopeBtnInactive].join(" ")}
            style={{ padding: "9px 20px" }}
          >
            <Layers size={14} />
            {isLoading ? "Starting…" : "Sync + Route"}
          </button>
      )}
    </div>
  );
}

const TERMINAL_STATUSES = new Set(["completed", "failed", "cancelled"]);
export default function Dashboard() {
  const qc = useQueryClient();
  const [confirmClear, setConfirmClear] = useState(false);
  const [expandedJobId, setExpandedJobId] = useState<string | null>(null);
  const pageVisible = usePageVisible();

  const { data: immich } = useQuery({
    queryKey: ["immich-settings"],
    queryFn: getImmichSettings,
    refetchInterval: pageVisible ? 120_000 : false,
  });

  const { data: assetCount } = useQuery<{ count: number }>({
    queryKey: ["asset-count"],
    queryFn: () => getAssetCount(),
  });

  const { data: jobs = [] } = useQuery<JobRun[]>({
    queryKey: ["jobs", { limit: 10 }],
    queryFn: () => getJobs({ limit: 10 }),
    refetchInterval: (query) => {
      const currentJobs = (query.state.data ?? []) as JobRun[];
      const hasActiveJob = currentJobs.some((job) => !TERMINAL_STATUSES.has(job.status) && job.status !== "paused");
      return pageVisible && hasActiveJob ? 3_000 : false;
    },
  });
  const activeJob = jobs.find((j) => !TERMINAL_STATUSES.has(j.status) && j.status !== "paused");
  const activeRoutingJob = jobs.find(
    (j) => j.job_type === "routing_classification"
      && !TERMINAL_STATUSES.has(j.status)
      && j.status !== "paused",
  );

  const { data: nodes = [] } = useQuery<RoutingNode[]>({
    queryKey: ["routing-nodes-flat"],
    queryFn: listRoutingNodes,
    refetchInterval: false,
  });

  const { data: plans = [] } = useQuery<RoutingPlan[]>({
    queryKey: ["routing-plans"],
    queryFn: () => listRoutingPlans(),
    refetchInterval: pageVisible ? (activeRoutingJob ? 3_000 : 60_000) : false,
  });

  const enabledLeaves = nodes.filter((n) => n.is_leaf && n.enabled);
  const pendingPlans = plans.filter(
    (p) => p.status === "ready" || p.status === "draft" || p.status === "partially_applied",
  );
  const reviewablePlans = pendingPlans.filter((plan) => plan.item_count > 0);
  const reviewPlan = (
    activeRoutingJob
      ? reviewablePlans.find((plan) => plan.job_id === activeRoutingJob.id)
      : undefined
  ) ?? reviewablePlans[0];
  const pendingPlanItems = reviewPlan?.item_count ?? 0;

  const routeMutation = useMutation({
    mutationFn: (force: boolean) => startRoutingClassify({ force }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["jobs"] });
      qc.invalidateQueries({ queryKey: ["routing-plans"] });
    },
  });

  const syncMutation = useMutation({
    mutationFn: (params: {
      scope: SyncScope;
      album_ids?: string[];
      runRoutingAfter: boolean;
      syncMode: SyncMode;
    }) =>
      startSyncJob({
        scope: params.scope,
        album_ids: params.album_ids,
        run_routing_after: params.runRoutingAfter,
        quick_sync: params.syncMode === "quick",
        full_sync: params.syncMode === "full",
      }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["jobs"] });
      qc.invalidateQueries({ queryKey: ["asset-count"] });
    },
  });

  const clearMutation = useMutation({
    mutationFn: clearTerminalJobs,
    onSuccess: () => {
      setConfirmClear(false);
      qc.invalidateQueries({ queryKey: ["jobs"] });
      qc.invalidateQueries({ queryKey: ["job"] });
      qc.invalidateQueries({ queryKey: ["routing-plans"] });
      qc.invalidateQueries({ queryKey: ["routing-plan-summary"] });
      qc.invalidateQueries({ queryKey: ["routing-plan-items"] });
    },
  });

  const terminalJobs = jobs.filter((j) => TERMINAL_STATUSES.has(j.status));

  return (
    <div className={styles.page}>
      <div className="pageHeader" style={{ marginBottom: 32 }}>
        <div style={{ display: "flex", alignItems: "center", gap: 10 }}>
          <MobileSidebarToggle />
          <h1 style={{ fontSize: "var(--text-2xl)", fontWeight: 700, color: "var(--text-primary)", margin: 0 }}>Dashboard</h1>
        </div>
        <p style={{ fontSize: "var(--text-md)", color: "var(--text-muted)", margin: "4px 0 0" }}>
          AI-first photo routing for Immich
        </p>
      </div>

      {immich && (
        <div className={[styles.statusBanner, immich.connected ? styles.statusBannerOk : styles.statusBannerErr].join(" ")}>
          {immich.connected
            ? <CheckCircle size={16} color="var(--color-success)" />
            : <AlertTriangle size={16} color="var(--color-error)" />}
          <span>
            {immich.connected
              ? `Connected to Immich — ${immich.asset_count?.toLocaleString()} total assets`
              : `Immich not connected${immich.error ? `: ${immich.error}` : ""}`}
          </span>
          {!immich.connected && (
            <Link to="/settings" className={styles.statusBannerLink}>Configure →</Link>
          )}
        </div>
      )}

      <div className={styles.statsRow}>
        <StatCard
          label="Synced Assets"
          value={assetCount?.count?.toLocaleString() ?? "—"}
          icon={<Database size={16} color="var(--accent)" />}
          to="/assets"
        />
        <StatCard
          label="Routing Leaves"
          value={enabledLeaves.length}
          icon={<Network size={16} color="#a78bfa" />}
          to="/routing"
        />
        <StatCard
          label="Pending Plan Items"
          value={pendingPlanItems}
          color={pendingPlanItems ? "var(--color-warning)" : "var(--text-primary)"}
          icon={<GitBranch size={16} color="var(--color-warning)" />}
          warning={pendingPlanItems > 0}
          to={reviewPlan
            ? `/routing/plans?plan=${encodeURIComponent(reviewPlan.id)}`
            : "/routing/plans"}
        />
      </div>

      <WorkflowPanel
        onSync={(scope, albumIds, runRoutingAfter, syncMode) =>
          syncMutation.mutate({
            scope,
            album_ids: albumIds,
            runRoutingAfter,
            syncMode,
          })
        }
        onRoute={(force) => routeMutation.mutate(force)}
        isLoading={syncMutation.isPending || routeMutation.isPending}
        disabled={!!activeJob}
      />

      {activeJob && (
        <div className={styles.section}>
          <h2 className={styles.sectionTitle}>Active Job</h2>
          <div className={styles.jobCard}>
            <div
              className={styles.jobCardHeader}
              onClick={() => setExpandedJobId(expandedJobId === activeJob.id ? null : activeJob.id)}
            >
              <div style={{ flex: 1 }}><JobProgressBar job={activeJob} compact /></div>
              {expandedJobId === activeJob.id ? <ChevronUp size={14} color="var(--text-muted)" /> : <ChevronDown size={14} color="var(--text-muted)" />}
            </div>
            {expandedJobId === activeJob.id && (
              <div className={styles.jobCardDetail}><JobDetail jobId={activeJob.id} /></div>
            )}
          </div>
        </div>
      )}

      {jobs.length > 0 && (
        <div className={styles.section}>
          <div className={styles.sectionHeader}>
            <h2 className={styles.sectionTitle} style={{ margin: 0 }}>Recent Jobs</h2>
            <div style={{ display: "flex", gap: 10, alignItems: "center" }}>
              {terminalJobs.length > 0 && (
                confirmClear ? (
                  <div className={styles.clearRow}>
                    <span className={styles.clearConfirmText}>
                      Delete all finished jobs, their history, and plans (including unapproved suggestions)?
                    </span>
                    <button
                      onClick={() => clearMutation.mutate()}
                      style={{ padding: "3px 10px", borderRadius: 6, border: "none", background: "#dc2626", color: "white", fontSize: "var(--text-xs)", fontWeight: 600, cursor: "pointer" }}
                    >Yes</button>
                    <button
                      onClick={() => setConfirmClear(false)}
                      style={{ padding: "3px 10px", borderRadius: 6, border: "1px solid var(--border)", background: "transparent", color: "var(--text-muted)", fontSize: "var(--text-xs)", cursor: "pointer" }}
                    >Cancel</button>
                    {clearMutation.isError && <span role="alert">{clearMutation.error.message}</span>}
                  </div>
                ) : (
                  <button
                    onClick={() => setConfirmClear(true)}
                    style={{ display: "flex", alignItems: "center", gap: 5, padding: "4px 10px", borderRadius: 6, border: "1px solid var(--border)", background: "transparent", color: "var(--text-muted)", fontSize: "var(--text-sm)", cursor: "pointer" }}
                  >
                    <Trash2 size={12} /> Clear finished
                  </button>
                )
              )}
              <Link to="/jobs" className={styles.sectionLink}>View all →</Link>
            </div>
          </div>
          <div className={styles.jobList}>
            {jobs.slice(0, 5).map((job) => (
              <div key={job.id} className={styles.jobCard}>
                <div
                  className={styles.jobCardHeader}
                  onClick={() => setExpandedJobId(expandedJobId === job.id ? null : job.id)}
                >
                  <div style={{ flex: 1 }}><JobProgressBar job={job} compact /></div>
                  {expandedJobId === job.id ? <ChevronUp size={14} color="var(--text-muted)" /> : <ChevronDown size={14} color="var(--text-muted)" />}
                </div>
                {expandedJobId === job.id && (
                  <div className={styles.jobCardDetail}><JobDetail jobId={job.id} /></div>
                )}
              </div>
            ))}
          </div>
        </div>
      )}
    </div>
  );
}
