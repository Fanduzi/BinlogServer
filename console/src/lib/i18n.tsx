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
    tls: {
      sectionTitle: '源库 TLS 加密',
      summaryPlaintext: '明文（未启用 TLS）',
      summaryConfigured: '已启用：{mode}',
      expand: '配置 TLS',
      collapse: '收起 TLS',
      mode: 'TLS 模式',
      modeDisabled: 'disabled（明文）',
      modePreferred: 'preferred（优先加密，降级明文）',
      modeRequired: 'required（强制加密，不校验证书）',
      modeVerifyCA: 'verify-ca（校验 CA 证书链）',
      modeVerifyIdentity: 'verify-identity（校验 CA 与主机名）',
      modeHintDisabled: '明文连接源库；清空已有 TLS 配置时显式发送 mode=disabled。',
      modeHintPreferred: '服务端支持 TLS 时自动加密，否则回退明文；不可设置证书路径。',
      modeHintRequired: '强制使用 TLS 加密但不验证服务端证书，可选配置客户端双向认证（mTLS）。',
      modeHintVerifyCA: '校验服务端证书由指定 CA 签发，但不校验主机名。',
      modeHintVerifyIdentity: '严格校验服务端证书链及主机名，推荐生产环境使用。',
      ca: 'CA 证书路径（source.tls.ca）',
      caPlaceholder: '/etc/binlog-server/certs/ca.pem',
      caHint: 'Worker 所在主机上可读的服务端 CA PEM 文件路径。',
      cert: '客户端证书路径（source.tls.cert）',
      certPlaceholder: '/etc/binlog-server/certs/client-cert.pem',
      key: '客户端私钥路径（source.tls.key）',
      keyPlaceholder: '/etc/binlog-server/certs/client-key.pem',
      mtlsHint: '双向认证（mTLS）可选：cert 与 key 必须同时填写或同时留空。',
      serverName: '服务端主机名（source.tls.server_name）',
      serverNamePlaceholder: '留空时默认使用 source.host',
      serverNameHint: '仅 verify-identity 模式生效，用于匹配服务端证书 SAN/CN。',
      detailLabel: '源库 TLS',
      detailPlaintext: '明文（disabled）',
      detailMtls: 'mTLS',
      validationInvalidMode:
        'source.tls.mode 不合法，仅支持 disabled / preferred / required / verify-ca / verify-identity',
      validationCaRequired: 'verify-ca 与 verify-identity 模式必须填写 source.tls.ca',
      validationCertKeyPair: 'source.tls.cert 与 source.tls.key 必须同时填写或同时留空',
      validationExtraFields: 'disabled 与 preferred 模式不允许设置 ca、cert、key 或 server_name',
      validationCaDisallowed: 'source.tls.ca 仅适用于 verify-ca 和 verify-identity 模式',
      validationServerNameDisallowed: 'source.tls.server_name 仅适用于 verify-identity 模式',
    },
    waive: {
      btnWaive: '豁免',
      btnUnwaive: '撤销豁免',
      btnManageUnwaive: '撤销已有豁免',
      showResolved: '查看历史 / 已解决',
      hideResolved: '仅看未解决',
      resolvedBadge: '已解决',
      waiveHistoryBtn: '告警历史 / 豁免',
      dialogTitle: '豁免 GTID_HOLE 告警',
      dialogDesc:
        '将精确的 GTID 缺口范围绑定为豁免记录（ADR 0009）。仅 GTID_HOLE 支持豁免；若实际缺口范围变化，告警将重新触发。',
      fieldTaskId: '任务 ID',
      fieldKind: '告警类型',
      fieldSubject: '分段 / 对象（subject）',
      fieldSubjectPlaceholder: '例如 mysql-bin.000004',
      fieldEvidence: 'GTID 缺口范围（evidence）',
      fieldEvidencePlaceholder: '例如 3e11fa47-71ca-11e1-9e33-c80aa9429562:4-5',
      fieldEvidenceHint: '需填写与告警精确匹配的 MySQL 或 MariaDB 规范 GTID 区间。',
      fieldReason: '豁免原因（reason）',
      fieldReasonPlaceholder: '说明已知晓并接受此缺口的原因（例如人工空事务跳过）',
      fieldActor: '操作人（actor，可选）',
      fieldActorPlaceholder: '留空默认 operator',
      submitWaive: '确认豁免',
      unwaiveTitle: '撤销 GTID_HOLE 豁免',
      unwaiveDesc: '清除指定任务与分段的 GTID_HOLE 豁免记录，下次健康评估将按实际链路重新判定。',
      unwaiveConfirmBody: '确认清除任务 #{taskId} 分段 {subject} 的 GTID_HOLE 豁免记录吗？',
      submitUnwaive: '确认撤销',
      onlyGtidHoleHint: '服务端仅允许对 GTID_HOLE 类型执行豁免或撤销豁免。',
      validationRequired: 'task_id、subject、evidence 与 reason 均为必填项',
      validationUnwaiveRequired: 'task_id 与 subject 为必填项',
      waivedToast: '已提交豁免（{subject}），正在刷新告警状态',
      unwaivedToast: '已撤销豁免（{subject}），正在刷新告警状态',
      unsupportedNotice: '当前服务端未启用告警豁免接口（HTTP 501）。',
      openFindingsPanelTitle: '全局未解除健康告警（{count}）',
      openFindingsPanelHint:
        '来自 GET /api/findings，可在此直接对 GTID_HOLE 告警执行豁免或跳转任务详情。',
      viewTask: '查看任务',
      noOpenFindings: '当前无全局未解除健康告警。',
    },
    restoreWizard: {
      title: '恢复覆盖核查与预演向导',
      hint: '检查目标时间点或 GTID 是否落在连续可恢复链内，并生成无副作用的预检清单、SHA-256 清单与 restore.sh 脚本。',
      targetModeLabel: '恢复目标',
      targetAt: '按 UTC 时间点（at）',
      targetGtid: '按单个 MySQL GTID（gtid）',
      targetLatest: '恢复到最新已拉取位置（latest）',
      atLabel: '目标时间（UTC）',
      atPlaceholder: 'YYYY-MM-DD HH:MM:SS 或 RFC3339',
      gtidLabel: '单个 MySQL GTID',
      gtidPlaceholder: '3e11fa47-71ca-11e1-9e33-c80aa9429562:42',
      gtidMariaDbHint:
        '当前源库为 MariaDB，服务端不支持按单个 MySQL GTID 核查覆盖，请使用 UTC 时间点或 latest。',
      latestHint:
        '使用已拉取链路的最新事件作为恢复目标（直接生成恢复预案，不单独调用 /coverage）。',
      useLatestWindow: '填入窗口最晚时间',
      fullBackupLabel: '全量备份的 @@gtid_executed（可选）',
      fullBackupPlaceholder:
        '例如 3e11fa47-71ca-11e1-9e33-c80aa9429562:1-100（用于预检是否缺口或重叠）',
      fullBackupHint:
        '传入全量备份时的 gtid_executed 可自动校验与增量链起点的衔接关系，留空则标记为人工核对。',
      btnCheckCoverage: '核查覆盖',
      btnBuildPlan: '生成恢复预案',
      btnCopyRestoreSh: '复制 restore.sh',
      btnDownloadRestoreSh: '下载 restore.sh',
      btnDownloadManifest: '下载 SHA-256 清单',
      btnDownloadBundle: '下载回放包（tar）',
      btnCopyStep: '复制命令',
      clusterUnsupportedTitle: '集群模式暂不支持覆盖查询与恢复预案',
      clusterUnsupportedBody:
        '当前服务端返回 HTTP 501（未实现）。在多节点集群模式下覆盖核查与恢复预案正在接入中，您仍可使用上方可恢复窗口与定点回放功能。',
      verdictReady: '可恢复：预检全部通过',
      verdictAttention: '基本就绪：存在待确认或人工核对项',
      verdictBlocked: '不可直接恢复：存在阻断项或未覆盖',
      verdictReadyDesc: '目标位置位于连续链内且自动预检均为绿色，可按下方步骤校验并执行。',
      verdictAttentionDesc:
        '目标位置已覆盖，但仍有需人工核对或未近期巡检的本地分段，请逐项确认后再执行。',
      verdictBlockedDesc:
        '目标未被覆盖或存在红灯预检项（如校验不匹配、全量备份缺口或重叠），请先处理问题。',
      coverageCovered: '已覆盖',
      coverageUncovered: '未覆盖',
      coverageWindow: '保留时间窗口',
      coverageStartFrom: '回放起点',
      coverageStopAt: '停止位点',
      coverageSegmentsTitle: '命中分段前缀（{count}）',
      coverageNoSegments: '无命中分段。',
      coverageBreaksTitle: '链路缺口 / 断档（{count}）',
      prechecksTitle: '恢复前预检清单',
      precheckGreen: '通过',
      precheckYellow: '注意',
      precheckRed: '阻断',
      precheckManual: '人工核对',
      precheckName: {
        window: '恢复窗口覆盖',
        checksum: '分段校验与完整性',
        full_backup_gtid: '全量备份 GTID 衔接',
        target_settings: '目标实例参数核对',
        client_version: '回放客户端版本核对',
      },
      prerequisitesTitle: '前置条件',
      stepsTitle: '执行步骤',
      stepKind: {
        download: '下载远程分段',
        verify: '校验 SHA-256',
        apply: '执行回放',
      },
      stepFilesCount: '{count} 个文件',
      manifestTitle: 'SHA-256 文件清单（{count}）',
      manifestEmpty: '当前预案未包含文件。',
      colSegment: '分段',
      colSize: '大小',
      colChecksum: '校验状态',
      colSha256: 'SHA-256',
      colVerifiedAt: '最近校验',
      colLocation: '存储位置',
      restoreShTitle: '生成的恢复脚本（restore.sh）',
      readmeTitle: '操作说明（README）',
      copiedRestoreSh: '已复制 restore.sh',
      downloadedRestoreSh: '已下载 restore.sh',
      downloadedManifest: '已下载 SHA-256 清单',
      downloadedBundle: '已下载恢复回放包',
      copiedStep: '已复制步骤命令',
      validationTargetRequired: '请先填写目标 UTC 时间或 GTID',
      sourceCheckTitle: '按源库跨任务覆盖核查',
      sourceCheckHint:
        '通过 GET /api/coverage 检查指定源库（host:port）下所有任务在目标时间点或 GTID 的恢复覆盖情况。',
      sourceInputLabel: '源库地址（host:port）',
      sourceInputPlaceholder: '例如 127.0.0.1:3306 或 [::1]:3306',
      sourceFillFromLookup: '带入当前查询源库',
      sourceCheckBtn: '核查源库覆盖',
      sourceResultEmpty: '源库 {source} 下暂无匹配任务。',
      sourceTasksMatched: '源库 {source} 匹配 {count} 个任务',
      sourceValidationRequired: '请输入合法的源库 host:port 以及目标时间或 GTID',
    },
    verification: {
      panelTitle: '备份完整性校验与恢复演练',
      panelHint: '基于任务分段清单、校验告警与 RESTORE_DRILL 事件汇总当前备份保障状态。',
      integrityLabel: '完整性校验状态',
      integrityHealthy: '校验正常',
      integrityWarning: '存在校验提醒',
      integrityFailed: '存在完整性异常',
      integrityIdle: '暂无已封存分段',
      sealedSegments: '已封存分段',
      digestsRecorded: '已记录 SHA-256',
      checksumMatched: '对象校验一致',
      checksumMismatched: '校验不一致',
      checksumUnverified: '已上传待复核',
      lastVerifiedAt: '最近校验时间（来自覆盖核查）',
      verifyFindingsCount: '完整性相关告警',
      drillLabel: '最近恢复演练（RESTORE_DRILL）',
      drillPassed: '演练通过',
      drillFailed: '演练失败',
      drillRefused: '演练已拒绝',
      drillNone: '暂无演练记录',
      drillLastRun: '最近一次演练',
      drillEventsCount: '时间线演练记录数：{count}',
      overviewTitle: '备份校验与恢复演练态势',
      overviewHint:
        '汇总全局未解除的完整性校验、恢复演练及 GTID 缺口告警；各任务历史演练记录可在任务详情抽屉查看。',
      overviewVerifyOk: '备份校验：无未解除异常',
      overviewVerifyIssues: '备份校验：{count} 项未解除告警',
      overviewDrillOk: '恢复演练：无未解除失败',
      overviewDrillIssues: '恢复演练：{count} 项未解除异常',
      overviewGtidHoleIssues: 'GTID 缺口：{count} 项（支持精确豁免）',
      overviewViewAlerts: '前往异常与告警处理',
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
    tls: {
      sectionTitle: 'Source TLS Encryption',
      summaryPlaintext: 'Plaintext (TLS disabled)',
      summaryConfigured: 'Enabled: {mode}',
      expand: 'Configure TLS',
      collapse: 'Hide TLS',
      mode: 'TLS Mode',
      modeDisabled: 'disabled (plaintext)',
      modePreferred: 'preferred (TLS if offered, else plaintext)',
      modeRequired: 'required (TLS without cert verification)',
      modeVerifyCA: 'verify-ca (verify CA chain)',
      modeVerifyIdentity: 'verify-identity (verify CA and hostname)',
      modeHintDisabled:
        'Connect to the source in plaintext. Clearing an existing TLS block sends explicit mode=disabled.',
      modeHintPreferred:
        'Use TLS when the source offers it and fall back to plaintext otherwise. Certificate paths are not allowed.',
      modeHintRequired:
        'Require TLS without validating the server certificate. Optional client cert/key enables mTLS.',
      modeHintVerifyCA:
        'Verify the server certificate against the configured CA file without checking hostname.',
      modeHintVerifyIdentity:
        'Verify both the server CA chain and hostname. Recommended for production sources.',
      ca: 'CA Certificate Path (source.tls.ca)',
      caPlaceholder: '/etc/binlog-server/certs/ca.pem',
      caHint: 'Path to the server CA PEM file readable on the worker host.',
      cert: 'Client Certificate Path (source.tls.cert)',
      certPlaceholder: '/etc/binlog-server/certs/client-cert.pem',
      key: 'Client Key Path (source.tls.key)',
      keyPlaceholder: '/etc/binlog-server/certs/client-key.pem',
      mtlsHint: 'Optional mutual TLS (mTLS): cert and key must both be set or both be empty.',
      serverName: 'Server Name (source.tls.server_name)',
      serverNamePlaceholder: 'Defaults to source.host when empty',
      serverNameHint:
        'Used only with verify-identity to override the expected certificate SAN/CN hostname.',
      detailLabel: 'Source TLS',
      detailPlaintext: 'Plaintext (disabled)',
      detailMtls: 'mTLS',
      validationInvalidMode:
        'source.tls.mode must be disabled, preferred, required, verify-ca, or verify-identity',
      validationCaRequired: 'source.tls.ca is required for verify-ca and verify-identity',
      validationCertKeyPair: 'source.tls.cert and source.tls.key must both be set or both be empty',
      validationExtraFields:
        'disabled and preferred modes do not accept ca, cert, key, or server_name',
      validationCaDisallowed: 'source.tls.ca is only used with verify-ca and verify-identity',
      validationServerNameDisallowed: 'source.tls.server_name is only used with verify-identity',
    },
    waive: {
      btnWaive: 'Waive',
      btnUnwaive: 'Un-waive',
      btnManageUnwaive: 'Remove Waiver',
      showResolved: 'Include resolved',
      hideResolved: 'Open only',
      resolvedBadge: 'Resolved',
      waiveHistoryBtn: 'Finding History / Waivers',
      dialogTitle: 'Waive GTID_HOLE Finding',
      dialogDesc:
        'Bind exact canonical GTID range evidence to a waiver (ADR 0009). Only GTID_HOLE is waivable; if the hole range changes, the finding re-opens automatically.',
      fieldTaskId: 'Task ID',
      fieldKind: 'Finding Kind',
      fieldSubject: 'Segment / Subject',
      fieldSubjectPlaceholder: 'e.g. mysql-bin.000004',
      fieldEvidence: 'GTID Hole Evidence',
      fieldEvidencePlaceholder: 'e.g. 3e11fa47-71ca-11e1-9e33-c80aa9429562:4-5',
      fieldEvidenceHint: 'Exact MySQL or MariaDB GTID range(s) matching the finding evidence.',
      fieldReason: 'Reason',
      fieldReasonPlaceholder: 'Explain why this GTID hole is known and accepted',
      fieldActor: 'Actor (optional)',
      fieldActorPlaceholder: 'Defaults to operator when empty',
      submitWaive: 'Confirm Waive',
      unwaiveTitle: 'Remove GTID_HOLE Waiver',
      unwaiveDesc:
        'Clear a stored GTID_HOLE waiver so the health evaluator re-evaluates the chain normally.',
      unwaiveConfirmBody: 'Remove the GTID_HOLE waiver for task #{taskId}, subject {subject}?',
      submitUnwaive: 'Remove Waiver',
      onlyGtidHoleHint: 'Only GTID_HOLE findings support waive and un-waive operations.',
      validationRequired: 'task_id, subject, evidence, and reason are required',
      validationUnwaiveRequired: 'task_id and subject are required',
      waivedToast: 'Waiver recorded for {subject}; refreshing findings',
      unwaivedToast: 'Waiver removed for {subject}; refreshing findings',
      unsupportedNotice: 'Alert waivers are not available on this server (HTTP 501).',
      openFindingsPanelTitle: 'Global Open Findings ({count})',
      openFindingsPanelHint:
        'Loaded from GET /api/findings. Waive active GTID_HOLE findings or jump straight to the task detail drawer.',
      viewTask: 'Open Task',
      noOpenFindings: 'No open health findings across the deployment.',
    },
    restoreWizard: {
      title: 'Coverage & Restore-Plan Wizard',
      hint: 'Check whether a UTC instant or MySQL GTID is covered by the retained chain, and generate a read-only preflight plan with SHA-256 manifest and restore.sh.',
      targetModeLabel: 'Restore Target',
      targetAt: 'UTC Timestamp (at)',
      targetGtid: 'Single MySQL GTID (gtid)',
      targetLatest: 'Latest Copied Event (latest)',
      atLabel: 'Target Time (UTC)',
      atPlaceholder: 'YYYY-MM-DD HH:MM:SS or RFC3339',
      gtidLabel: 'Single MySQL GTID',
      gtidPlaceholder: '3e11fa47-71ca-11e1-9e33-c80aa9429562:42',
      gtidMariaDbHint:
        'This task uses MariaDB flavor; single MySQL GTID coverage is not supported. Use UTC timestamp or latest instead.',
      latestHint:
        'Plan restore through the latest copied event in the retained chain (builds restore plan directly without a separate /coverage query).',
      useLatestWindow: 'Fill latest window time',
      fullBackupLabel: 'Full Backup @@gtid_executed (optional)',
      fullBackupPlaceholder:
        'e.g. 3e11fa47-71ca-11e1-9e33-c80aa9429562:1-100 (checks continuity and overlap)',
      fullBackupHint:
        'Paste @@gtid_executed from your full backup to verify it reaches the chain start without overlapping applied transactions. Leave empty for manual check.',
      btnCheckCoverage: 'Check Coverage',
      btnBuildPlan: 'Build Restore Plan',
      btnCopyRestoreSh: 'Copy restore.sh',
      btnDownloadRestoreSh: 'Download restore.sh',
      btnDownloadManifest: 'Download SHA-256 Manifest',
      btnDownloadBundle: 'Download Replay Bundle (tar)',
      btnCopyStep: 'Copy command',
      clusterUnsupportedTitle: 'Coverage & Restore Plan Unavailable in Cluster Mode',
      clusterUnsupportedBody:
        'This server returned HTTP 501 (Not Implemented). Coverage and restore-plan endpoints are not enabled in cluster mode yet; you can continue using the Recovery Window and PITR tools above.',
      verdictReady: 'Ready to Restore: All Preflight Checks Passed',
      verdictAttention: 'Attention Required: Manual or Advisory Checks Pending',
      verdictBlocked: 'Blocked: Target Uncovered or Critical Precheck Failed',
      verdictReadyDesc:
        'Target is inside a continuous chain and all automated prechecks passed. Follow the ordered steps below.',
      verdictAttentionDesc:
        'Target is covered, but manual operator checks or unverified local segments require confirmation before applying.',
      verdictBlockedDesc:
        'Target is not covered or a blocking precheck failed (checksum mismatch, backup GTID hole, or overlap). Resolve before restoring.',
      coverageCovered: 'Covered',
      coverageUncovered: 'Not Covered',
      coverageWindow: 'Retained Window',
      coverageStartFrom: 'Start From',
      coverageStopAt: 'Stop At',
      coverageSegmentsTitle: 'Matched Segment Prefix ({count})',
      coverageNoSegments: 'No segments matched.',
      coverageBreaksTitle: 'Chain Breaks / Gaps ({count})',
      prechecksTitle: 'Preflight Prechecks',
      precheckGreen: 'Pass',
      precheckYellow: 'Warn',
      precheckRed: 'Blocked',
      precheckManual: 'Manual',
      precheckName: {
        window: 'Recovery Window Coverage',
        checksum: 'Segment Checksum & Verification',
        full_backup_gtid: 'Full Backup GTID Continuity',
        target_settings: 'Target Server Settings',
        client_version: 'Replay Client Version',
      },
      prerequisitesTitle: 'Prerequisites',
      stepsTitle: 'Restore Steps',
      stepKind: {
        download: 'Download Segments',
        verify: 'Verify SHA-256',
        apply: 'Apply Binlogs',
      },
      stepFilesCount: '{count} files',
      manifestTitle: 'SHA-256 Manifest ({count})',
      manifestEmpty: 'No files in manifest.',
      colSegment: 'Segment',
      colSize: 'Size',
      colChecksum: 'Checksum',
      colSha256: 'SHA-256',
      colVerifiedAt: 'Last Verified',
      colLocation: 'Location',
      restoreShTitle: 'Generated restore.sh',
      readmeTitle: 'Operator README',
      copiedRestoreSh: 'restore.sh copied',
      downloadedRestoreSh: 'restore.sh downloaded',
      downloadedManifest: 'SHA-256 manifest downloaded',
      downloadedBundle: 'Replay bundle downloaded',
      copiedStep: 'Step command copied',
      validationTargetRequired: 'Enter a target UTC timestamp or GTID first',
      sourceCheckTitle: 'Cross-Task Source Coverage Check',
      sourceCheckHint:
        'Query GET /api/coverage to verify whether retained chains for all tasks on a source (host:port) cover a UTC timestamp or MySQL GTID.',
      sourceInputLabel: 'Source (host:port)',
      sourceInputPlaceholder: 'e.g. 127.0.0.1:3306 or [::1]:3306',
      sourceFillFromLookup: 'Use lookup source',
      sourceCheckBtn: 'Check Source Coverage',
      sourceResultEmpty: 'No tasks matched source {source}.',
      sourceTasksMatched: '{count} task(s) matched for {source}',
      sourceValidationRequired: 'Enter a valid source host:port and a target timestamp or GTID',
    },
    verification: {
      panelTitle: 'Backup Verification & Restore Drill',
      panelHint:
        'Summarized from catalog segment metadata, active verification findings, and RESTORE_DRILL events.',
      integrityLabel: 'Verification Status',
      integrityHealthy: 'Verified',
      integrityWarning: 'Attention',
      integrityFailed: 'Integrity Issue',
      integrityIdle: 'No Sealed Segments',
      sealedSegments: 'Sealed Segments',
      digestsRecorded: 'SHA-256 Recorded',
      checksumMatched: 'Checksum Match',
      checksumMismatched: 'Checksum Mismatch',
      checksumUnverified: 'Uploaded Unverified',
      lastVerifiedAt: 'Last Verified (from Coverage)',
      verifyFindingsCount: 'Verification Findings',
      drillLabel: 'Latest Restore Drill (RESTORE_DRILL)',
      drillPassed: 'Drill Passed',
      drillFailed: 'Drill Failed',
      drillRefused: 'Drill Refused',
      drillNone: 'No Drill Recorded',
      drillLastRun: 'Last Drill',
      drillEventsCount: 'Drill events in timeline: {count}',
      overviewTitle: 'Backup Verification & Restore Drills',
      overviewHint:
        'Aggregated from open verification, restore drill, and GTID hole findings. Open a task drawer for per-task drill history and segment digests.',
      overviewVerifyOk: 'Verification: No open findings',
      overviewVerifyIssues: 'Verification: {count} open finding(s)',
      overviewDrillOk: 'Restore Drills: No open failures',
      overviewDrillIssues: 'Restore Drills: {count} open finding(s)',
      overviewGtidHoleIssues: 'GTID Holes: {count} open (waivable)',
      overviewViewAlerts: 'Open Alerts',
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

export function listCatalogKeys(locale: Locale): string[] {
  const out: string[] = []
  const walk = (node: unknown, prefix: string) => {
    if (!node || typeof node !== 'object' || Array.isArray(node)) return
    for (const [k, v] of Object.entries(node as Record<string, unknown>)) {
      const next = prefix ? `${prefix}.${k}` : k
      if (typeof v === 'string') out.push(next)
      else walk(v, next)
    }
  }
  walk(catalogs[locale], '')
  return out.sort()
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
