// Message catalogs live in src/locales (the classic Vue console at
// /ui-classic/ reads the same files, so wording stays identical). Interpolation follows vue-i18n's
// named "{name}" form; a missing key returns the key, as vue-i18n does.
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from 'react'
import en from '../locales/en.json'
import zhCN from '../locales/zh-CN.json'

export type Locale = 'zh-CN' | 'en'
const SAVED_LOCALE_KEY = 'locale'
// Strings the Vue console got from Element Plus or that only the new Console
// needs. Everything else comes from the shared catalogs above.
type Tree = { [k: string]: unknown }
const isTree = (v: unknown): v is Tree => !!v && typeof v === 'object' && !Array.isArray(v)

/** Deep merge, so a console-only key never replaces a whole shared namespace. */
export function mergeCatalog(base: Tree, extra: Tree): Tree {
  const out: Tree = { ...base }
  for (const [k, v] of Object.entries(extra)) {
    out[k] = isTree(v) && isTree(out[k]) ? mergeCatalog(out[k] as Tree, v) : v
  }
  return out
}

const consoleOnly = {
  'zh-CN': {
    panel: {
      hosts: '{count} 台源库',
    },
    empty: {
      noSources: '暂无源库覆盖数据',
      noWorkers: '暂无 Worker 节点',
    },
    filter: {
      title: '筛选与排序',
      hint: '状态按全局查询，其余筛选当前页',
      sortByDelay: '按延迟从高到低（当前页）',
      alertFirst: '仅显示告警任务（当前页）',
      replicationScope: '复制状态（当前页）',
      activeCount: '筛选 · {count} 项生效',
      toggleShow: '展开筛选',
      toggleHide: '收起筛选',
      clearInput: '清空输入',
      sourceBanner: '当前仅显示源库 {source} 的任务',
      clearSource: '清除源库筛选',
    },
    workersView: { status: '状态', load: '任务', heartbeat: '心跳' },
    pagination: { total: '共 {total} 条', perPage: '{size}条/页', prev: '上一页', next: '下一页' },
    migration: {
      notFoundTitle: '页面不存在',
      notFoundBody: '这个地址没有对应的页面。',
      backToTasks: '返回任务列表',
    },
    theme: {
      label: '外观主题',
      system: '跟随系统',
      light: '浅色',
      dark: '深色',
      switchTooltip: '切换外观（当前：{mode}）',
    },
    freshness: {
      justNow: '刚刚更新',
      secondsAgo: '{n} 秒前',
      minutesAgo: '{n} 分钟前',
      syncing: '同步中…',
      failed: '同步失败',
      lastUpdated: '上次更新：{time}',
      autoOn: '每 10 秒自动刷新（点击关闭）',
      autoOff: '自动刷新：关（点击开启每 10 秒刷新）',
      autoShortOn: '自动刷新：开',
      autoShortOff: '自动刷新：关',
      autoPaused: '自动刷新已暂停（编辑中或标签页在后台）',
    },
    command: {
      trigger: '快速跳转',
      placeholder: '搜索页面、任务或快捷操作…',
      views: '工作区',
      tasks: '当前页任务',
      tasksPaged: '当前页任务（{shown} / {total}）',
      actions: '快捷操作',
      empty: '未找到匹配的页面、任务或操作',
      switchLang: '切换界面语言为 English',
      toggleAutoRefresh: '切换自动刷新',
      cycleTheme: '切换浅色 / 深色 / 跟随系统',
      openSettings: '打开设置',
      hint: '↑↓ 选择 · Enter 确认 · Esc 关闭',
    },
    emptyState: {
      noTasksTitle: '还没有备份任务',
      noTasksDesc: '新建一个任务即可开始集中拉取 MySQL 或 MariaDB 的 binlog。',
      noAlertsTitle: '当前没有告警任务',
      noAlertsDesc: '本页任务未检测到失败、异常、损坏或超阈值延迟。',
      viewAllTasks: '查看全部任务',
      noMatchesTitle: '没有符合条件的任务',
      noMatchesDesc: '尝试放宽关键词或筛选条件，或切换到其他分页查看。',
      noFiles: '暂无已落盘分段文件',
      noEvents: '暂无事件记录',
      noSourcesDesc: '创建备份任务后，这里会自动汇总每台源库的覆盖状态。',
      noWorkersDesc: '当前没有已注册的 Worker 节点上报心跳。',
      loadFailedTitle: '加载数据失败',
      retry: '重试',
    },
    formSections: {
      basics: '基本信息',
      source: '源库连接',
      startAndRetention: '复制起点与保留策略',
      clusterKeyAuto: '已根据任务名自动生成，可手动修改',
      hostPlaceholder: '例如 10.0.0.12（支持直接粘贴 host:port）',
      hostPortSplit: '已自动拆分主机和端口：{host}:{port}',
      showPassword: '显示密码',
      hidePassword: '隐藏密码',
      startLatest: '最新位点（LATEST）',
      startFilePos: '指定文件与位点（FILE_POS）',
      startGtid: '指定 GTID 集合（GTID）',
      discardTitle: '放弃未保存的修改？',
      discardBody: '关闭后，当前已填写的配置不会保存。',
      keepEditing: '继续编辑',
      discardAction: '放弃修改',
      batchPlaceholder: '每行一条，例如：\norders-prod,10.0.0.12,3306\n10.0.0.13:3306',
      tokenConfigured: '已配置',
      tokenUnset: '未配置',
      clearToken: '清除令牌',
    },
    desiredRun: {
      RUN: '运行',
      STOP: '停止',
      mismatch: '与当前状态不一致',
    },
    drawerUx: {
      settling: '状态变更中，正在同步最新状态…',
      alreadyRunning: '任务已在运行中',
      alreadyStopped: '任务已停止',
      copied: '已复制',
      copy: '复制',
      restartAction: '重新启动',
      deleteTitle: '删除任务「{name}」？',
      deleteBody: '将永久删除任务 #{id}（{name}）及其元数据，此操作不可撤销。',
      deleteRunningBody: '任务 #{id}（{name}）当前仍在运行，删除将立即中断 binlog 拉取且不可撤销。',
      storageStartTitle: '检测到备份不一致，确认仍要启动？',
      storageStartBody:
        '该任务的本地分段与 checkpoint 不一致，直接启动可能扩大损坏范围。建议先基于安全 GTID 新建接续任务。',
      storageStartConfirm: '仍要启动',
      createFollowUp: '基于此 GTID 新建接续任务',
      createNewPrimary: '为新主库新建任务',
      pitrStopLabel: '停止时间（UTC）',
      pitrGtidLabel: '停止 GTID',
      pitrStartLabel: '开始时间（UTC，可选）',
      pitrExecutedLabel: '恢复库已执行 GTID（可选）',
      pitrUseLatest: '填入窗口最晚时间',
      pitrConflictStop: '「停止时间」与「停止 GTID」二选一即可，同时填写将被服务端拒绝。',
      pitrConflictStart: '「开始时间」与「已执行 GTID」不能同时使用，建议只填其中一项。',
      overviewClusterNote: '多 Worker 集群模式运行中，可在「Worker 运维」查看各节点心跳与负载。',
      overviewSingleNote: '当前为单机模式，所有备份任务均由本进程直接调度与拉取。',
      viewWorkers: '查看 Worker 明细',
      filterSourceTasks: '筛选源库 {source} 的任务',
      copySourceAddr: '复制源库地址',
      sourceCopied: '已复制源库地址 {source}',
      resizeHandle: '拖拽调整抽屉宽度',
      healthPosture: '任务健康分布',
    },
    failedReason: {
      SOURCE_AUTH: '源库认证失败',
      LOG_BIN_OFF: '源库未开启 Binlog',
      SOURCE_SWITCHOVER: '源库发生主从切换',
      SOURCE_UNREACHABLE: '源库连续不可达',
      STORAGE_INCONSISTENT: '存储分段不一致',
      CHAIN_OWNER_GONE: '原持有节点离线',
      LEGACY_UNKNOWN: '旧版遗留失败',
    },
    failedReasonHint: {
      SOURCE_AUTH: '请检查复制账号、密码、权限或 TLS 配置，修改保存后再启动任务。',
      LOG_BIN_OFF: '源库当前未开启 log_bin，请在源库启用 Binlog 或修正源库地址后再启动。',
      SOURCE_SWITCHOVER: '源库实例身份已变化，请按下方指引确认恢复窗口并为新主库新建任务。',
      SOURCE_UNREACHABLE: '连续多次连接源库失败，请确认网络连通性、端口及源库状态后再启动。',
      STORAGE_INCONSISTENT: '本地分段与 checkpoint 不一致，请参考下方存储告警基于安全 GTID 接续。',
      CHAIN_OWNER_GONE:
        '该任务采用按节点本地存储且原持有 Worker 已离线，需待原节点恢复或迁移分段目录后手动启动。',
      LEGACY_UNKNOWN: '该任务在升级前即处于失败状态，请结合最近错误与事件核查后手动启动。',
    },
    findingKind: {
      DUMP_STALLED: '拉取流停滞',
      SEGMENT_UNREADABLE: '分段文件损坏不可读',
      SEGMENT_OVERLAP: '分段文件重叠冲突',
      SEGMENT_NOT_ON_WORKER: '分段文件不在当前 Worker',
      SEGMENT_MISSING: '分段文件缺失',
      SEGMENT_EMPTY_LEFTOVER: '残留空分段文件',
      SEGMENT_DAMAGED: '分段文件校验损坏',
      CHAIN_INDEX_GAP: '分段链序号断档',
      GTID_HOLE: 'GTID 序列存在缺口',
      LEGACY_FAILBACK: '旧版故障回切分段',
      CHECKPOINT_AHEAD: '位点领先于已落盘分段',
      ORPHAN_ROW: '目录表存在孤立记录',
      UPLOAD_UNVERIFIED: '对象存储上传校验失败',
      UPLOAD_RECORD_FAILED: '上传记录写入失败',
      UPLOAD_LATE: '对象存储上传延迟超限',
      UPLOAD_CLOCK_SKEW: '对象存储时钟偏差异常',
      METADATA_WRITE_BLOCKED: '元数据写入受阻',
      META_UNREACHABLE: '元数据库不可达',
      META_LOCK_STALLED: '租约行锁长时间阻塞',
      MIXED_VERSION: '集群存在旧版本节点',
      HEALTH_STORE_UNAVAILABLE: '健康存储表不可用',
      HEALTH_STORE_DEGRADED: '健康存储读写降级',
      HEALTH_STALE: '健康评估结果过期',
      SEAL_FACTS_ABSENT: '缺少封存事实元数据',
      FINDINGS_PERSIST_FAILED: '告警落盘失败（仅内存保存）',
      TASK_RECORDS_FAILED: '本地任务记录读写失败',
      TASK_PERSIST_FAILED: '任务状态持久化失败',
      EVENT_PERSIST_FAILED: '任务事件持久化失败',
      EVENT_READ_FAILED: '任务事件读取失败',
      DUMP_CLEANUP_PERSIST_FAILED: '拉取清理标记写入失败',
      DISK_LIST_FAILED: '本地备份目录列举失败',
      OPEN_TAIL_CUT_FAILED: '开放尾部事务截断失败',
      METRIC_SOURCE_FAILED: '任务指标采集失败',
      RETENTION_RECORD_FAILED: '保留策略记录失败',
      RETRY_LOOP_FAILED: '上传重试循环异常',
      TASK_TRANSITION_STALLED: '状态切换停滞',
      TASK_UNADOPTED: '本地残留任务目录未纳管',
      TASK_NO_PROGRESS: '任务长时间无复制进度',
      SOURCE_UNREACHABLE: '源库持续不可达',
      TASK_FAILED: '任务处于失败终态',
      EPOCH_LOST: '任务租约纪元丢失',
      VERIFY_FAILED: '备份完整性校验失败',
      OBJECT_CORRUPT: '对象存储分段校验损坏',
      LOCAL_UNREADABLE: '本地分段目录不可读',
      DRILL_FAILED: '恢复演练校验失败',
      DRILL_REFUSED: '恢复演练被安全策略拒绝',
    },
    findingSeverity: {
      CRITICAL: '严重',
      WARNING: '告警',
      INFO: '信息',
    },
    diagnostics: {
      failedTitle: '任务失败原因：{reason}',
      editConfig: '修改配置',
      openFindingsTitle: '健康告警（{count}）',
      openFindingsCount: '{count} 项告警',
      clusterFindingsTitle: '集群健康告警（{count}）',
      clusterFindingsHint: '以下为集群级未解除告警，可能影响任务认领、元数据写入或健康持久化。',
      occurrences: '{count} 次',
      findingsFallback: '当前任务存在 {count} 项未解除健康告警，但未能拉取到明细。',
    },
  },
  en: {
    filter: {
      title: 'Filters & Sort',
      hint: 'State filters all tasks; others filter this page',
      sortByDelay: 'Highest delay first (current page)',
      alertFirst: 'Alert tasks only (current page)',
      replicationScope: 'Replication status (current page)',
      activeCount: 'Filters · {count} active',
      toggleShow: 'Show filters',
      toggleHide: 'Hide filters',
      clearInput: 'Clear input',
      sourceBanner: 'Filtered by source {source}',
      clearSource: 'Clear source filter',
    },
    workersView: { status: 'Status', load: 'Tasks', heartbeat: 'Heartbeat' },
    pagination: { total: 'Total {total}', perPage: '{size}/page', prev: 'Previous', next: 'Next' },
    migration: {
      notFoundTitle: 'Page not found',
      notFoundBody: 'Nothing lives at this address.',
      backToTasks: 'Back to tasks',
    },
    theme: {
      label: 'Theme',
      system: 'System',
      light: 'Light',
      dark: 'Dark',
      switchTooltip: 'Switch theme ({mode})',
    },
    freshness: {
      justNow: 'Just now',
      secondsAgo: '{n}s ago',
      minutesAgo: '{n}m ago',
      syncing: 'Syncing…',
      failed: 'Sync failed',
      lastUpdated: 'Last updated: {time}',
      autoOn: 'Auto-refreshing every 10s (click to turn off)',
      autoOff: 'Auto-refresh: Off (click to poll every 10s)',
      autoShortOn: 'Auto-refresh: On',
      autoShortOff: 'Auto-refresh: Off',
      autoPaused: 'Auto-refresh paused while editing or tab is hidden',
    },
    command: {
      trigger: 'Jump to…',
      placeholder: 'Search views, tasks, or actions…',
      views: 'Views',
      tasks: 'Tasks on this page',
      tasksPaged: 'Tasks on this page ({shown} / {total})',
      actions: 'Actions',
      empty: 'No matching views, tasks, or actions',
      switchLang: 'Switch language to 简体中文',
      toggleAutoRefresh: 'Toggle auto-refresh',
      cycleTheme: 'Cycle Light / Dark / System theme',
      openSettings: 'Open settings',
      hint: '↑↓ Navigate · Enter Select · Esc Close',
    },
    emptyState: {
      noTasksTitle: 'No backup tasks yet',
      noTasksDesc: 'Create a task to start backing up binlogs from MySQL or MariaDB.',
      noAlertsTitle: 'All clear — no alert tasks',
      noAlertsDesc: 'No failed, abnormal, damaged, or delayed tasks on this page.',
      viewAllTasks: 'View all tasks',
      noMatchesTitle: 'No tasks match your filters',
      noMatchesDesc: 'Try broadening your search or filters, or check another page.',
      noFiles: 'No binlog segments yet',
      noEvents: 'No events recorded yet',
      noSourcesDesc: 'Sources appear here automatically once backup tasks are created.',
      noWorkersDesc: 'No registered workers are reporting heartbeats yet.',
      loadFailedTitle: 'Failed to load data',
      retry: 'Retry',
    },
    formSections: {
      basics: 'Basics',
      source: 'Source Connection',
      startAndRetention: 'Start Position & Retention',
      clusterKeyAuto: 'Auto-filled from task name; edit to customize',
      hostPlaceholder: 'e.g. 10.0.0.12 (paste host:port to split)',
      hostPortSplit: 'Split host and port: {host}:{port}',
      showPassword: 'Show password',
      hidePassword: 'Hide password',
      startLatest: 'Latest position (LATEST)',
      startFilePos: 'File & position (FILE_POS)',
      startGtid: 'GTID set (GTID)',
      discardTitle: 'Discard unsaved changes?',
      discardBody: 'Your edits to this form will be lost if you close it.',
      keepEditing: 'Keep editing',
      discardAction: 'Discard changes',
      batchPlaceholder: 'One per line, e.g.\norders-prod,10.0.0.12,3306\n10.0.0.13:3306',
      tokenConfigured: 'Configured',
      tokenUnset: 'Not set',
      clearToken: 'Clear token',
    },
    desiredRun: {
      RUN: 'Run',
      STOP: 'Stop',
      mismatch: 'Differs from current state',
    },
    drawerUx: {
      settling: 'Transitioning — waiting for task to settle…',
      alreadyRunning: 'Task is already running',
      alreadyStopped: 'Task is already stopped',
      copied: 'Copied',
      copy: 'Copy',
      restartAction: 'Restart',
      deleteTitle: 'Delete task "{name}"?',
      deleteBody:
        'This permanently deletes task #{id} ({name}) and its metadata. This cannot be undone.',
      deleteRunningBody:
        'Task #{id} ({name}) is still running. Deleting it will immediately stop binlog collection and cannot be undone.',
      storageStartTitle: 'Backup mismatch detected — start anyway?',
      storageStartBody:
        'Stored segments do not match the checkpoint. Starting this task again may worsen the gap. Creating a follow-up task from the safe GTID is recommended.',
      storageStartConfirm: 'Start anyway',
      createFollowUp: 'Create follow-up task',
      createNewPrimary: 'Create task for new primary',
      pitrStopLabel: 'Stop time (UTC)',
      pitrGtidLabel: 'Stop GTID',
      pitrStartLabel: 'Start time (UTC, optional)',
      pitrExecutedLabel: 'Executed GTID on target (optional)',
      pitrUseLatest: 'Use latest window time',
      pitrConflictStop: 'Use either Stop time or Stop GTID; setting both will be rejected.',
      pitrConflictStart: 'Start time and Executed GTID cannot be combined; fill only one.',
      overviewClusterNote:
        'Running in multi-worker cluster mode. View node heartbeats and load in Workers.',
      overviewSingleNote:
        'Running in single-process mode. This process schedules and pulls all tasks directly.',
      viewWorkers: 'View Workers',
      filterSourceTasks: 'Filter tasks for {source}',
      copySourceAddr: 'Copy host:port',
      sourceCopied: 'Copied source {source}',
      resizeHandle: 'Drag to resize drawer width',
      healthPosture: 'Task health distribution',
    },
    failedReason: {
      SOURCE_AUTH: 'Source authentication failed',
      LOG_BIN_OFF: 'Source binlog disabled',
      SOURCE_SWITCHOVER: 'Source primary switched',
      SOURCE_UNREACHABLE: 'Source unreachable',
      STORAGE_INCONSISTENT: 'Storage segments inconsistent',
      CHAIN_OWNER_GONE: 'Chain owner worker offline',
      LEGACY_UNKNOWN: 'Legacy failure',
    },
    failedReasonHint: {
      SOURCE_AUTH:
        'Check the replication user, password, grants, or TLS settings, update the task, and start again.',
      LOG_BIN_OFF:
        'log_bin is off on the source database. Enable binlog on the source or point to the right host, then start.',
      SOURCE_SWITCHOVER:
        'The source identity changed. Review the recovery window below and create a task for the new primary.',
      SOURCE_UNREACHABLE:
        'Repeated connection attempts failed. Verify network reachability, port, and source availability before starting.',
      STORAGE_INCONSISTENT:
        'Stored segments diverge from the checkpoint. Follow the storage alert below to continue from a safe GTID.',
      CHAIN_OWNER_GONE:
        'Per-node storage owner is offline. Bring the original worker back or move its segment directory, then start.',
      LEGACY_UNKNOWN:
        'This task was already failed before upgrade. Inspect recent errors and events before starting.',
    },
    findingKind: {
      DUMP_STALLED: 'Binlog stream stalled',
      SEGMENT_UNREADABLE: 'Corrupt / unreadable segment',
      SEGMENT_OVERLAP: 'Overlapping segments',
      SEGMENT_NOT_ON_WORKER: 'Segment missing on worker',
      SEGMENT_MISSING: 'Segment missing',
      SEGMENT_EMPTY_LEFTOVER: 'Empty leftover segment',
      SEGMENT_DAMAGED: 'Damaged segment checksum',
      CHAIN_INDEX_GAP: 'Segment chain index gap',
      GTID_HOLE: 'GTID sequence hole',
      LEGACY_FAILBACK: 'Legacy failback segment',
      CHECKPOINT_AHEAD: 'Checkpoint ahead of segments',
      ORPHAN_ROW: 'Orphan catalog record',
      UPLOAD_UNVERIFIED: 'Object upload unverified',
      UPLOAD_RECORD_FAILED: 'Upload catalog write failed',
      UPLOAD_LATE: 'Object upload overdue',
      UPLOAD_CLOCK_SKEW: 'Object storage clock skew',
      METADATA_WRITE_BLOCKED: 'Metadata write blocked',
      META_UNREACHABLE: 'Metadata store unreachable',
      META_LOCK_STALLED: 'Task lease lock stalled',
      MIXED_VERSION: 'Mixed protocol versions in cluster',
      HEALTH_STORE_UNAVAILABLE: 'Health store unavailable',
      HEALTH_STORE_DEGRADED: 'Health store degraded',
      HEALTH_STALE: 'Health evaluation stale',
      SEAL_FACTS_ABSENT: 'Seal fact metadata absent',
      FINDINGS_PERSIST_FAILED: 'Findings persistence failed',
      TASK_RECORDS_FAILED: 'Local task records failed',
      TASK_PERSIST_FAILED: 'Task state persistence failed',
      EVENT_PERSIST_FAILED: 'Task event persistence failed',
      EVENT_READ_FAILED: 'Task event read failed',
      DUMP_CLEANUP_PERSIST_FAILED: 'Dump cleanup marker write failed',
      DISK_LIST_FAILED: 'Local backup directory list failed',
      OPEN_TAIL_CUT_FAILED: 'Open segment tail cut failed',
      METRIC_SOURCE_FAILED: 'Task metric collection failed',
      RETENTION_RECORD_FAILED: 'Retention audit write failed',
      RETRY_LOOP_FAILED: 'Upload retry loop failed',
      TASK_TRANSITION_STALLED: 'State transition stalled',
      TASK_UNADOPTED: 'Unadopted local task directory',
      TASK_NO_PROGRESS: 'No replication progress',
      SOURCE_UNREACHABLE: 'Source continuously unreachable',
      TASK_FAILED: 'Task failed',
      EPOCH_LOST: 'Task lease epoch lost',
      VERIFY_FAILED: 'Backup integrity verification failed',
      OBJECT_CORRUPT: 'Corrupt object segment',
      LOCAL_UNREADABLE: 'Local backup directory unreadable',
      DRILL_FAILED: 'Restore drill failed',
      DRILL_REFUSED: 'Restore drill refused',
    },
    findingSeverity: {
      CRITICAL: 'Critical',
      WARNING: 'Warning',
      INFO: 'Info',
    },
    diagnostics: {
      failedTitle: 'Failure cause: {reason}',
      editConfig: 'Edit config',
      openFindingsTitle: 'Open Health Findings ({count})',
      openFindingsCount: '{count} findings',
      clusterFindingsTitle: 'Cluster Health Findings ({count})',
      clusterFindingsHint:
        'Active cluster-level findings that may block task claims, metadata writes, or health persistence.',
      occurrences: '{count}×',
      findingsFallback:
        'This task has {count} open health finding(s), but detailed records could not be loaded.',
    },
  },
}

const catalogs: Record<Locale, unknown> = {
  'zh-CN': mergeCatalog(zhCN, consoleOnly['zh-CN']),
  en: mergeCatalog(en, consoleOnly.en),
}

export function getLocale(): Locale {
  try {
    const saved = localStorage.getItem(SAVED_LOCALE_KEY)
    if (saved === 'zh-CN' || saved === 'en') return saved
  } catch {
    // ignore storage failures
  }
  return 'zh-CN'
}

export function setLocale(locale: Locale) {
  try {
    localStorage.setItem(SAVED_LOCALE_KEY, locale)
  } catch {
    // ignore storage failures
  }
  if (typeof document !== 'undefined') document.documentElement.lang = locale
}

function lookup(catalog: unknown, key: string): string | undefined {
  let node: unknown = catalog
  for (const part of key.split('.')) {
    if (node && typeof node === 'object' && part in node) {
      node = (node as Record<string, unknown>)[part]
    } else {
      return undefined
    }
  }
  return typeof node === 'string' ? node : undefined
}

export function hasCatalogKey(locale: Locale, key: string): boolean {
  return lookup(catalogs[locale], key) !== undefined
}

export type TFunction = (key: string, params?: Record<string, unknown>) => string

export function makeT(locale: Locale): TFunction {
  return (key, params) => {
    const msg = lookup(catalogs[locale], key) ?? lookup(catalogs.en, key) ?? key
    // vue-i18n literal interpolation: {'@@server_uuid'} renders @@server_uuid.
    return msg.replace(
      /\{'([^']*)'\}|\{(\w+)\}/g,
      (m, literal: string | undefined, name: string) => {
        if (literal !== undefined) return literal
        return params && name in params ? String(params[name]) : m
      },
    )
  }
}

/**
 * Translate a key built from server data (a state, status or reason). When the
 * catalog has no such key, return the fallback instead of the raw key, so an
 * unknown value never shows as "state.FOO".
 */
export function tKnown(
  t: TFunction,
  key: string,
  fallback: string,
  params?: Record<string, unknown>,
) {
  const text = t(key, params)
  return text === key ? fallback : text
}

interface I18nValue {
  locale: Locale
  t: TFunction
  changeLocale: (next: Locale) => void
}

const I18nContext = createContext<I18nValue>({
  locale: 'zh-CN',
  t: makeT('zh-CN'),
  changeLocale: () => {},
})

export function I18nProvider({ children }: { children: ReactNode }) {
  const [locale, setLocaleState] = useState<Locale>(getLocale)

  useEffect(() => {
    if (typeof document !== 'undefined') document.documentElement.lang = locale
  }, [locale])

  useEffect(() => {
    const onStorage = (e: StorageEvent) => {
      if (e.key === SAVED_LOCALE_KEY) setLocaleState(getLocale())
    }
    window.addEventListener('storage', onStorage)
    return () => window.removeEventListener('storage', onStorage)
  }, [])

  const changeLocale = useCallback((next: Locale) => {
    setLocale(next)
    setLocaleState(next)
  }, [])

  // Stable across renders unless locale actually changes.
  const value = useMemo(() => ({ locale, t: makeT(locale), changeLocale }), [locale, changeLocale])
  return <I18nContext.Provider value={value}>{children}</I18nContext.Provider>
}

export function useI18n() {
  return useContext(I18nContext)
}
