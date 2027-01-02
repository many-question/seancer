'use strict';

const byId = id => document.getElementById(id);

const I18N = {
  en: {
    _lang: 'en',
    _title: 'Séancer — AI-Native EDA Dispatch Protocol & Interface',
    _copy: 'Copy',
    _copied: 'Copied',
    _manualCopy: 'Select & copy',
    _tradLabel: 'Traditional',
    _coreAria: 'Summon a burst of EDA compute jobs',
    'nav.overview': 'Overview',
    'nav.scenarios': 'Why Seancer',
    'nav.compare': 'Compare',
    'nav.use': 'Get Started',
    'hero.license': 'MIT License',
    'hero.lead': 'An open <strong>AI-native EDA dispatch protocol &amp; interface layer</strong>. AI coding agents run Spectre and Calibre through one stable contract—decoupled from compute backends while PDKs and licenses stay server-side.',
    'hero.ctaPrimary': 'Use with Your Agent',
    'hero.ctaSecondary': 'Releases',
    'hero.specs': 'AI-native open protocol <b>/</b> App-layer interface <b>/</b> PDKs stay on server <b>/</b> MIT',
    's1.kicker': '01 / What Seancer Is',
    's1.title': 'One AI-native protocol layer—decoupled from compute backends.',
    's1.doc': 'Docs',
    'topo.agent': 'AI Agent',
    'topo.entry': 'Entry Gateway',
    'topo.entrySub': '1-hop relay',
    'topo.worker': 'Compute Backends',
    'topo.workerSub': 'Local · Cloud (Roadmap)',
    'topo.oversight': 'Human Oversight',
    'topo.ops': 'Fleet Ops',
    'topo.opsSub': 'seancer-ops over OpenSSH',
    'topo.roleLabel': 'Role',
    's2.kicker': '02 / Why Seancer',
    's2.title': 'Built for autonomous IC design loops',
    's2.doc': 'Adapters',
    'sc.c1t': 'Autonomous PVT Sweeps',
    'sc.c1p': 'Run Spectre 26.1 across corners and variables using logical PDK keys—zero hardcoded site paths, structured summaries back.',
    'sc.c2t': 'Signoff Loops Agents Understand',
    'sc.c2p': 'Calibre 2025.2 DRC, LVS, and PEX separate design violations (<code>exit 7</code>) from tool crashes so agents inspect reports and iterate.',
    'sc.c3t': 'One Entry, Decoupled Compute',
    'sc.c3p': 'Configure one gateway today to route across 1-hop local workers by live quotes; planned cloud and cluster backends (K8s, Slurm, LSF) slot in behind the same protocol.',
    'sc.c3s': '1-Hop Relay · Cloud Roadmap',
    'sc.c4t': 'Crash-Safe Long Runs',
    'sc.c4p': 'Idempotent <code>--run-id</code> recovery prevents duplicate jobs from burning licenses, with blocking waits instead of wasteful polling.',
    'sc.c4s': '--run-id · Zero polling',
    's3.kicker': '03 / Traditional Flow vs. Seancer',
    's3.title': 'Why agents struggle on raw SSH & batch scripts',
    's3.doc': 'Client spec',
    'cmp.h1': 'Area',
    'cmp.h2': 'Traditional SSH / LSF / Slurm',
    'cmp.r1k': 'Agent Protocol',
    'cmp.r1a': 'Ad-hoc SSH shells and fragile log regexes.',
    'cmp.r1b': 'Open AI-native protocol: JSON CLI, MCP, and self-describing kinds.',
    'cmp.r2k': 'PDK & IP Boundary',
    'cmp.r2a': 'NFS paths hardcoded into netlists and prompts.',
    'cmp.r2b': 'Logical PDK keys; tools, rules, and licenses stay on-server.',
    'cmp.r3k': 'Retries & Verdicts',
    'cmp.r3a': 'Blind retries burn licenses; crashes blur DRC failures.',
    'cmp.r3b': 'Idempotent <code>--run-id</code> recovery; <code>exit 7</code> marks design violations.',
    'cmp.r4k': 'Compute & Scaling',
    'cmp.r4a': 'Tightly coupled to one scheduler, jump host, or box.',
    'cmp.r4b': 'App-layer interface: 1-hop local clusters today; K8s, Slurm & cloud planned (Roadmap).',
    'cmp.r5k': 'Waiting & Oversight',
    'cmp.r5a': '<code>sleep</code> loops burn tokens; SSH to <code>tail</code> logs.',
    'cmp.r5b': 'Blocking waits for agents; zero-build UI and <code>seancer-ops</code> for humans.',
    's4.kicker': '04 / How to Use',
    's4.title': 'Just tell your agent',
    's4.sublead': 'You rarely type <code>seancer</code> commands yourself. Give your AI agent the Skill and talk to it in plain English.',
    's4.doc': 'Skills on GitHub',
    'u.st1b': 'Step 1',
    'u.st1t': 'Let your agent install Seancer & Skills',
    'u.p1tag': 'SETUP PROMPT · PASTE INTO CLAUDE CODE / CODEX / GEMINI',
    'u.p1': 'Install Seancer (client/v0.4.2) and the seancer-client skill from github.com/many-question/seancer, connect to my entry server using SEANCER_ENTRY_KEY, and verify with seancer servers.',
    'u.sk1': 'For IC design & verification agents',
    'u.sk2': 'For server & fleet ops agents',
    'u.dlTar': 'Download .tar.gz ↓',
    'u.dlBundle': 'Server bundle ↓',
    'u.st2b': 'Step 2',
    'u.st2t': 'Run EDA tasks with a single prompt',
    'u.p2tag': 'CIRCUIT SIMULATION',
    'u.p2': '/seancer-client Run a TT/SS/FF Spectre simulation on tb_ota.scs and summarize gain and phase margin.',
    'u.p3tag': 'PHYSICAL VERIFICATION',
    'u.p3': '/seancer-client Run Calibre DRC & LVS on top.gds, inspect any violations, and help fix them.',
    'u.p4tag': 'SERVER DEPLOYMENT',
    'u.p4': '/seancer-deploy Set up seancerd on our EDA server and expose Spectre 26.1 and Calibre 2025.2.',
    'u.st3b': 'Step 3',
    'u.st3t': 'Watch progress anytime & grab releases',
    'u.oversight': 'While your agent runs jobs, watch live queues, logs, and quotas in <code>seancer ui</code>, the Tauri desktop app, or the VS Code Remote-SSH sidebar.',
    'u.btnClient': 'Client v0.4.2',
    'u.btnServer': 'Server v0.3.5',
    'u.allRel': 'All Releases',
    'u.docs': 'Docs',
    'u.drawer': 'Direct release archives & SHA256SUMS',
    'u.colClient': 'Client · <code>client/v0.4.2</code>',
    'u.colServer': 'Server · <code>server/v0.3.5</code>',
    'ft.protocol': 'Protocol',
    'ft.client': 'Client',
    'ft.server': 'Server',
    'ft.ops': 'Ops',
    'ft.license': 'MIT License'
  },
  zh: {
    _lang: 'zh-CN',
    _title: 'Séancer — 面向 AI-Native 的 EDA 调度协议标准与应用接口层',
    _copy: '复制',
    _copied: '已复制',
    _manualCopy: '请手动复制',
    _tradLabel: '传统方案',
    _coreAria: '点击中心核心触发一轮 EDA 算力召唤波次',
    'nav.overview': '概览',
    'nav.scenarios': '场景优势',
    'nav.compare': '方案对比',
    'nav.use': '快速上手',
    'hero.license': 'MIT 开源协议',
    'hero.lead': '面向 <strong>AI-Native 场景的开放 EDA 调度协议标准与应用接口层</strong>。AI Agent 通过统一契约调用 Spectre 与 Calibre，与底层算力解耦，PDK 与 License 严留服务端。',
    'hero.ctaPrimary': '交给 Agent 使用',
    'hero.ctaSecondary': '下载发布版',
    'hero.specs': 'AI-Native 开放协议 <b>/</b> 聚焦应用接口层 <b>/</b> PDK 严留服务端 <b>/</b> MIT 开源',
    's1.kicker': '01 / Seancer 是什么',
    's1.title': '统一 AI-Native 协议与应用接口层，与底层算力解耦',
    's1.doc': '协议文档',
    'topo.agent': 'AI Agent',
    'topo.entry': '入口网关',
    'topo.entrySub': '单跳中转',
    'topo.worker': '算力执行侧',
    'topo.workerSub': '本地 · 云算力规划',
    'topo.oversight': '人类旁路观测',
    'topo.ops': '集群运维',
    'topo.opsSub': 'seancer-ops 无侵入 SSH',
    'topo.roleLabel': '角色定位',
    's2.kicker': '02 / 为什么用 Seancer',
    's2.title': '专为自主 IC 设计闭环打造',
    's2.doc': '适配器源码',
    'sc.c1t': '自主 PVT 与多角仿真',
    'sc.c1p': '通过逻辑 PDK 名调用 Spectre 26.1 扫工艺角与参数，网表零硬编码路径，直接拿结构化汇总。',
    'sc.c2t': 'Agent 读得懂的 Signoff 闭环',
    'sc.c2p': 'Calibre 2025.2 DRC/LVS/PEX 用 <code>exit 7</code> 严格区分设计违例与工具报错，方便 Agent 看报告并迭代修复。',
    'sc.c3t': '单入口接入，算力平滑演进',
    'sc.c3p': '配置单一网关即可按实时报价调度内网 1 跳节点；未来规划对接 K8s、Slurm、LSF 等云与集群算力，同一协议无缝衔接。',
    'sc.c3s': '1 跳中转 · 云算力规划',
    'sc.c4t': '长任务断连可安全恢复',
    'sc.c4p': '幂等 <code>--run-id</code> 防止超时重试重复烧 License，阻塞等待取代轮询，大幅节省上下文 Token。',
    'sc.c4s': '--run-id · 零轮询',
    's3.kicker': '03 / 传统方案 vs. Seancer',
    's3.title': '为什么 Agent 用不好传统 SSH 与批处理脚本',
    's3.doc': '客户端规范',
    'cmp.h1': '对比维度',
    'cmp.h2': '传统 SSH / LSF / Slurm 脚本',
    'cmp.r1k': 'Agent 调度协议',
    'cmp.r1a': '临时 SSH 脚本配脆弱正则抠日志。',
    'cmp.r1b': '开放 AI-Native 协议：JSON CLI、MCP 与动态 Schema。',
    'cmp.r2k': 'PDK 与 IP 边界',
    'cmp.r2a': 'NFS 路径硬编码进网表和 Prompt。',
    'cmp.r2b': '逻辑 PDK 查表，工具、规则与 License 严留服务端。',
    'cmp.r3k': '重试与失败语义',
    'cmp.r3a': '超时盲目重试烧 License，崩溃与 DRC 违例混为一谈。',
    'cmp.r3b': '幂等 <code>--run-id</code> 恢复，<code>exit 7</code> 明确标出设计违例。',
    'cmp.r4k': '算力解耦与扩展',
    'cmp.r4a': '强绑定单一调度器、跳板机与固定主机。',
    'cmp.r4b': '聚焦应用接口层：现有 1 跳本地集群，未来规划对接 K8s / Slurm / 云算力。',
    'cmp.r5k': '等待与人工观测',
    'cmp.r5a': '高频 <code>sleep</code> 轮询烧 Token，手工登录多机 <code>tail</code> 日志。',
    'cmp.r5b': 'Agent 阻塞等待；人类用零构建 UI 与 <code>seancer-ops</code> 随时旁看。',
    's4.kicker': '04 / 如何使用',
    's4.title': '直接吩咐你的 Agent',
    's4.sublead': '你几乎不需要手敲 <code>seancer</code> 命令。给 AI Agent 装好 Skill，平时用自然语言吩咐即可。',
    's4.doc': '查看 GitHub Skills',
    'u.st1b': '第 1 步',
    'u.st1t': '让 Agent 自动安装 Seancer 与配套 Skill',
    'u.p1tag': '安装提示词 · 粘贴到 CLAUDE CODE / CODEX / GEMINI',
    'u.p1': '请从 github.com/many-question/seancer 下载并安装 seancer-client skill 和对应平台的 seancer CLI，然后帮我配置接入入口服务器。',
    'u.sk1': '供 IC 设计 / 验证 Agent 使用',
    'u.sk2': '供集群部署 / 运维 Agent 使用',
    'u.dlTar': '下载 .tar.gz ↓',
    'u.dlBundle': '下载服务端包 ↓',
    'u.st2b': '第 2 步',
    'u.st2t': '一句话驱动日常 EDA 任务',
    'u.p2tag': '电路仿真',
    'u.p2': '/seancer-client 用 seancer 帮我跑 tb_ota.scs 的 TT/SS/FF 仿真，汇总增益和相位裕度。',
    'u.p3tag': '版图验证',
    'u.p3': '/seancer-client 用 seancer 对 top.gds 跑 Calibre DRC 和 LVS，排查违例并帮我修复。',
    'u.p4tag': '服务端部署',
    'u.p4': '/seancer-deploy 帮我在 EDA 服务器上部署 seancerd，并接入 Spectre 26.1 和 Calibre 2025.2。',
    'u.st3b': '第 3 步',
    'u.st3t': '随时旁路看进度 & 获取发布版',
    'u.oversight': 'Agent 跑任务期间，你可随时通过 <code>seancer ui</code>、Tauri 桌面版或 VS Code Remote-SSH 侧边栏查看队列、实时日志与配额。',
    'u.btnClient': '客户端 v0.4.2',
    'u.btnServer': '服务端 v0.3.5',
    'u.allRel': '全部发布版',
    'u.docs': '文档',
    'u.drawer': '展开全部直链压缩包与 SHA256SUMS',
    'u.colClient': '客户端 · <code>client/v0.4.2</code>',
    'u.colServer': '服务端 · <code>server/v0.3.5</code>',
    'ft.protocol': '协议',
    'ft.client': '客户端',
    'ft.server': '服务端',
    'ft.ops': '运维',
    'ft.license': 'MIT 开源协议'
  }
};

const NODES = {
  en: {
    agent: {
      title: 'AI Coding Agent',
      info: 'Primary operator. Speaks Seancer\'s open AI-native protocol via CLI, MCP, and Skills—running EDA tasks with one stable contract even as compute backends evolve.',
      boundary: 'Stable application interface: sends design files and logical PDK keys only.'
    },
    entry: {
      title: 'Entry Gateway',
      info: 'One reachable endpoint implementing the open HTTP/1.1 protocol. Clients auto-discover 1-hop workers and route jobs by live quotes.',
      boundary: 'Single-hop relay with per-node identity verification.'
    },
    worker: {
      title: 'Compute Backends (Local -> Cloud Roadmap)',
      info: 'Ships today with static Linux seancerd (Spectre 26.1, Calibre 2025.2, cgroup_bwrap). Roadmap: plug in Kubernetes, Slurm, LSF, and elastic cloud platforms behind the same protocol with zero changes to agents or skills.',
      boundary: 'Decoupled execution; PDKs, rule decks, and licenses never leave the server.'
    },
    oversight: {
      title: 'Human Oversight',
      info: 'Engineers follow live queues, logs, and verdicts side-by-side in the zero-build Web UI, Tauri desktop app, or VS Code Remote-SSH sidebar.',
      boundary: 'Authenticated loopback UI sharing local client state.'
    },
    ops: {
      title: 'Fleet Operations',
      info: 'Admins inspect node health, verify read-only PDKs, manage keys and quotas, and push rolling updates with seancer-ops over OpenSSH.',
      boundary: 'Agentless SSH—no extra management daemon or port.'
    }
  },
  zh: {
    agent: {
      title: 'AI 编程 Agent',
      info: '核心操作者。通过 CLI、MCP 与配套 Skill 对接 Seancer 开放的 AI-Native 调度协议，以统一契约驱动各类 EDA 任务，底层算力演进无需改上层。',
      boundary: '聚焦应用接口层：仅发送设计文件与逻辑 PDK 名。'
    },
    entry: {
      title: '统一入口网关',
      info: '对外暴露单一开放协议入口与密钥。客户端自动发现内网 1 跳算力节点，按实时报价择优路由。',
      boundary: '严格单跳中转，各节点独立校验身份标识。'
    },
    worker: {
      title: '算力执行侧（本地 → 云算力规划）',
      info: '当前开箱提供静态 Linux seancerd 本地与单跳后端（Spectre 26.1 / Calibre 2025.2 / cgroup_bwrap）；未来规划对接 Kubernetes、Slurm、LSF 及各类弹性云算力平台，上层 Agent 与 Skill 零改动。',
      boundary: '与接口层解耦；PDK、规则文件与 License 严留服务端。'
    },
    oversight: {
      title: '人类旁路观测',
      info: 'Agent 干活时，工程师随时通过零构建 Web UI、Tauri 桌面壳或 VS Code Remote-SSH 侧边栏看队列与日志。',
      boundary: '仅监听本机回环并带令牌鉴权，共享客户端状态库。'
    },
    ops: {
      title: '集群运维 (seancer-ops)',
      info: '管理员复用系统 OpenSSH 并发巡检节点健康、检查只读 PDK、管理用户配额并滚动升级二进制与适配器。',
      boundary: '无侵入 SSH 运维，无需额外驻留代理或开放管理端口。'
    }
  }
};

let currentLang = 'en';
let activeNode = 'agent';

function renderNode() {
  const data = NODES[currentLang][activeNode];
  byId('node-title').textContent = data.title;
  byId('node-info').textContent = data.info;
  byId('node-boundary').textContent = data.boundary;
}

function applyLang(lang, persist) {
  currentLang = lang === 'zh' ? 'zh' : 'en';
  const dict = I18N[currentLang];
  document.documentElement.lang = dict._lang;
  document.title = dict._title;

  document.querySelectorAll('[data-lang]').forEach(btn => {
    btn.setAttribute('aria-pressed', String(btn.dataset.lang === currentLang));
  });
  document.querySelectorAll('[data-i18n]').forEach(el => {
    const val = dict[el.dataset.i18n];
    if (val !== undefined) el.textContent = val;
  });
  document.querySelectorAll('[data-i18n-html]').forEach(el => {
    const val = dict[el.dataset.i18nHtml];
    if (val !== undefined) el.innerHTML = val;
  });
  document.querySelectorAll('.compare-table tbody td:nth-child(2)').forEach(td => {
    td.setAttribute('data-label', dict._tradLabel);
  });
  document.querySelectorAll('.copy-btn span').forEach(span => {
    span.textContent = dict._copy;
  });
  const coreBtnEl = byId('core-btn');
  if (coreBtnEl && typeof coreBtnEl.setAttribute === 'function') {
    coreBtnEl.setAttribute('aria-label', dict._coreAria);
    coreBtnEl.setAttribute('title', dict._coreAria);
  }
  renderNode();

  if (persist) {
    try { localStorage.setItem('seancer-lang', currentLang); } catch {}
  }
}

const nodeButtons = [...document.querySelectorAll('[data-node]')];
nodeButtons.forEach(btn => {
  btn.addEventListener('click', () => {
    activeNode = btn.dataset.node;
    nodeButtons.forEach(b => b.setAttribute('aria-pressed', String(b === btn)));
    renderNode();
  });
});

document.querySelectorAll('[data-lang]').forEach(btn => {
  btn.addEventListener('click', () => applyLang(btn.dataset.lang, true));
});

async function copyText(text, button) {
  let ok = false;
  try {
    await navigator.clipboard.writeText(text);
    ok = true;
  } catch {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.className = 'symbols';
    document.body.append(ta);
    ta.select();
    ok = document.execCommand('copy');
    ta.remove();
    button.focus({ preventScroll: true });
  }
  const label = button.querySelector('span');
  if (!label) return;
  const dict = I18N[currentLang];
  label.textContent = ok ? dict._copied : dict._manualCopy;
  clearTimeout(button._timer);
  button._timer = setTimeout(() => { label.textContent = I18N[currentLang]._copy; }, 1800);
}

document.querySelectorAll('[data-copy]').forEach(btn => {
  btn.addEventListener('click', () => {
    const target = byId(btn.dataset.copy);
    if (target) copyText(target.textContent.trim(), btn);
  });
});

let initial = 'en';
try {
  const param = new URLSearchParams(location.search).get('lang');
  if (param === 'zh' || param === 'en') {
    initial = param;
  } else {
    const saved = localStorage.getItem('seancer-lang');
    if (saved === 'zh' || saved === 'en') initial = saved;
  }
} catch {}
applyLang(initial, false);

/* ---------------------------------------------------------------------------
   Opus V3-1 Light-Field Compute Swarm Engine mapped to P5 Palette
   - 20 dual-orbit slots (8 inner + 12 outer), dormant -> spawning -> active -> evaporating
   - Pre-rendered offscreen halo sprites (zero per-frame radial gradients)
   - Strictly additive bursts (waves[] up to 8, per-slot pulses[] up to 4)
   --------------------------------------------------------------------------- */
(() => {
  const stage = byId('hero-stage');
  const canvas = byId('swarm-canvas');
  const coreTrigger = byId('core-btn');
  const coreBreath = byId('core-breath');

  if (!stage || !canvas || typeof canvas.getContext !== 'function') return;
  const ctx = canvas.getContext('2d');
  if (!ctx) return;

  const RGB = {
    cyan: '0, 212, 255',
    azure: '43, 149, 255',
    amber: '255, 159, 28',
    white: '230, 237, 243'
  };
  const HEX = {
    cyan: '#00D4FF',
    azure: '#2B95FF',
    amber: '#FF9F1C',
    white: '#E6EDF3'
  };
  const NODE_BODY = 'rgba(10, 16, 24, 0.88)';

  const GLYPHS = ['Sim', 'DRC', 'PEX', 'EM', 'LVS'];
  const TARGET_ACTIVE_MIN = 9;
  const TARGET_ACTIVE_MAX = 12;
  const BREATH_PERIOD = 5.4;
  const TAU = Math.PI * 2;
  const QUARTER = Math.PI / 2;
  const INNER_ORBIT = 0.248;
  const OUTER_ORBIT = 0.402;
  const MAX_WAVES = 8;
  const MAX_SLOT_PULSES = 4;
  const MAX_DPR = 2;
  const MIN_FRAME_MS = 31;
  const LINK_STEPS = 12;
  const MAX_FRAME_ERRORS = 4;
  const linkCoords = new Float32Array((LINK_STEPS + 1) * 2);

  const clamp = (v, lo, hi) => Math.max(lo, Math.min(hi, v));
  const easeOutCubic = t => 1 - Math.pow(1 - clamp(t, 0, 1), 3);
  const easeOutQuart = t => 1 - Math.pow(1 - clamp(t, 0, 1), 4);
  const easeInOutSine = t => -(Math.cos(Math.PI * clamp(t, 0, 1)) - 1) / 2;
  const easeOutBack = t => {
    const c1 = 1.2;
    const c3 = c1 + 1;
    const x = clamp(t, 0, 1) - 1;
    return 1 + c3 * x * x * x + c1 * x * x;
  };
  const angleDelta = (a, b) => Math.abs(Math.atan2(Math.sin(a - b), Math.cos(a - b)));

  function toneFor(glyph, ring) {
    if (glyph === 'EM') return 'amber';
    if (glyph === 'DRC') return ring === 1 ? 'azure' : 'cyan';
    if (glyph === 'LVS') return ring === 1 ? 'azure' : 'white';
    return 'cyan';
  }

  function makeSlot(id, ring, depth, angle, radiusFactor, i) {
    return {
      id,
      ring,
      depth,
      angle,
      radiusFactor,
      bendSign: i % 2 === 0 ? 1 : -1,
      driftPhase: i * 1.37 + ring * 0.9,
      driftSpeed: 0.36 + (i % 5) * 0.055,
      state: 'dormant',
      stateTime: 0,
      spawnDuration: 1.2,
      activeDuration: 5,
      evapDuration: 1.5,
      cooldown: 0,
      glyph: GLYPHS[i % GLYPHS.length],
      tone: 'cyan',
      pulses: [],
      pulseTimer: 0.8,
      returnSent: false,
      flash: 0,
      wake: null
    };
  }

  function buildSlots() {
    const list = [];
    const innerJitter = [0.014, -0.008, 0.006, -0.012];
    for (let i = 0; i < 8; i++) {
      const angle = ((22.5 + i * 45) * Math.PI) / 180 + (i % 2 === 0 ? 0.05 : -0.05);
      list.push(makeSlot(list.length, 0, 1, angle, INNER_ORBIT + innerJitter[i % 4], i));
    }
    for (let i = 0; i < 12; i++) {
      const angle = ((15 + i * 30) * Math.PI) / 180 + ((i % 3) - 1) * 0.035;
      const rf = OUTER_ORBIT + (i % 2 === 0 ? 0.012 : -0.01);
      list.push(makeSlot(list.length, 1, 0.8, angle, rf, i));
    }
    return list;
  }

  const slots = buildSlots();
  const waves = [];
  let glyphCursor = 0;
  let lastSpawnAngle = 0;
  let spawnCadenceTimer = 0.5;
  let ambientTimer = 2.6;
  let elapsed = 0;
  let coreGlow = 0;
  let lastGlowWritten = -1;
  let rafId = null;
  let lastFrameTs = null;
  let frameErrors = 0;
  let staticPreset = 0;
  let inView = true;

  let width = 560;
  let height = 560;
  let dpr = 1;
  let ambientGradient = null;
  const pointer = { targetX: 0, targetY: 0, x: 0, y: 0 };

  const motionQuery = window.matchMedia('(prefers-reduced-motion: reduce)');
  let reduced = motionQuery.matches;

  function makeHaloSprite(rgb, innerAlpha) {
    const size = 256;
    const c = document.createElement('canvas');
    c.width = size;
    c.height = size;
    const g = c.getContext('2d');
    const grad = g.createRadialGradient(size / 2, size / 2, 0, size / 2, size / 2, size / 2);
    grad.addColorStop(0, `rgba(${rgb}, ${innerAlpha})`);
    grad.addColorStop(0.32, `rgba(${rgb}, ${innerAlpha * 0.48})`);
    grad.addColorStop(0.62, `rgba(${rgb}, ${innerAlpha * 0.14})`);
    grad.addColorStop(1, `rgba(${rgb}, 0)`);
    g.fillStyle = grad;
    g.fillRect(0, 0, size, size);
    return c;
  }

  const SPRITES = {
    cyan: makeHaloSprite(RGB.cyan, 1),
    azure: makeHaloSprite(RGB.azure, 1),
    amber: makeHaloSprite(RGB.amber, 1),
    white: makeHaloSprite(RGB.white, 1)
  };

  function drawSprite(sprite, x, y, radius, alpha) {
    if (alpha <= 0.003 || radius <= 0.5) return;
    ctx.globalAlpha = alpha;
    ctx.drawImage(sprite, x - radius, y - radius, radius * 2, radius * 2);
    ctx.globalAlpha = 1;
  }

  function nextGlyph() {
    const g = GLYPHS[glyphCursor % GLYPHS.length];
    glyphCursor += 1;
    return g;
  }

  function activateSlot(slot, prewarm) {
    const glyph = nextGlyph();
    slot.glyph = glyph;
    slot.tone = toneFor(glyph, slot.ring);
    slot.spawnDuration = 1.1 + Math.random() * 0.25;
    slot.activeDuration = 4.2 + Math.random() * 2.4;
    slot.evapDuration = 1.45 + Math.random() * 0.3;
    slot.pulses = [];
    slot.returnSent = false;
    slot.flash = 0;
    slot.wake = null;

    if (prewarm) {
      slot.state = 'active';
      slot.stateTime = Math.random() * slot.activeDuration * 0.6;
      slot.pulseTimer = 0.3 + Math.random() * 1.2;
      slot.pulses.push({ t: 0.15 + Math.random() * 0.6, speed: 0.55 + Math.random() * 0.15, dir: 1 });
    } else {
      slot.state = 'spawning';
      slot.stateTime = 0;
      slot.pulseTimer = 0.5 + Math.random() * 0.5;
    }
    lastSpawnAngle = slot.angle;
  }

  function countActive() {
    let n = 0;
    for (let i = 0; i < slots.length; i++) {
      const st = slots[i].state;
      if (st === 'spawning' || st === 'active' || slots[i].wake) n += 1;
    }
    return n;
  }

  function pickDormantSlot() {
    let best = null;
    let bestScore = -Infinity;
    for (let i = 0; i < slots.length; i++) {
      const s = slots[i];
      if (s.state !== 'dormant' || s.cooldown > 0 || s.wake) continue;
      const score = angleDelta(s.angle, lastSpawnAngle) + Math.random() * 1.1;
      if (score > bestScore) {
        bestScore = score;
        best = s;
      }
    }
    return best;
  }

  function resetSlots() {
    for (let i = 0; i < slots.length; i++) {
      const s = slots[i];
      s.state = 'dormant';
      s.stateTime = 0;
      s.cooldown = 0;
      s.pulses = [];
      s.wake = null;
      s.flash = 0;
    }
  }

  function seedInitialSwarm() {
    resetSlots();
    waves.length = 0;
    const ids = [0, 2, 5, 7, 9, 12, 14, 17, 19, 10];
    for (let i = 0; i < ids.length; i++) activateSlot(slots[ids[i]], true);
  }

  function configureStaticSwarm(preset) {
    const presets = [
      [0, 2, 4, 6, 8, 10, 13, 15, 17, 19],
      [1, 3, 5, 7, 9, 11, 12, 14, 16, 18]
    ];
    const set = new Set(presets[preset % presets.length]);
    waves.length = 0;
    coreGlow = 0;
    for (let i = 0; i < slots.length; i++) {
      const s = slots[i];
      s.pulses = [];
      s.wake = null;
      s.flash = 0;
      if (set.has(i)) {
        s.state = 'active';
        s.stateTime = 2;
        s.activeDuration = 5;
        s.glyph = GLYPHS[(i + preset) % GLYPHS.length];
        s.tone = toneFor(s.glyph, s.ring);
        s.pulses.push({ t: 0.42 + (i % 3) * 0.14, speed: 0, dir: 1 });
      } else {
        s.state = 'dormant';
        s.stateTime = 0;
      }
    }
  }

  const BURST_RINGS = [
    { delay: 0, segs: 4, width: 2.3, tone: 'white', alpha: 0.62, twist: 0.16 },
    { delay: 0.11, segs: 4, width: 2.0, tone: 'cyan', alpha: 0.56, twist: -0.10 },
    { delay: 0.22, segs: 2, width: 1.8, tone: 'azure', alpha: 0.48, twist: -0.14 },
    { delay: 0.32, segs: 4, width: 1.3, tone: 'amber', alpha: 0.36, twist: 0.08 }
  ];
  const AMBIENT_RINGS = [
    { delay: 0, segs: 4, width: 1.1, tone: 'cyan', alpha: 0.20, twist: 0.05 },
    { delay: 0.16, segs: 2, width: 1.0, tone: 'azure', alpha: 0.14, twist: -0.04 }
  ];
  const WAVE_START = 0.075;
  const WAVE_REACH = 0.43;

  function waveRadiusFactor(wave, ring) {
    const p = (wave.age - ring.delay) / wave.duration;
    return WAVE_START + easeOutCubic(p) * WAVE_REACH;
  }

  function triggerCoreAnimation() {
    if (!coreTrigger || reduced) return;
    coreTrigger.classList.remove('is-bursting');
    void coreTrigger.offsetWidth;
    coreTrigger.classList.add('is-bursting');
  }

  /* Strictly additive click handler: never clears or resets in-flight waves, pulses, or live nodes */
  function summonBurst() {
    if (reduced) {
      staticPreset += 1;
      configureStaticSwarm(staticPreset);
      renderFrame();
      return;
    }

    triggerCoreAnimation();
    coreGlow = 1;

    const wave = { age: 0, duration: 1.85, rings: BURST_RINGS, burst: true };
    waves.push(wave);
    if (waves.length > MAX_WAVES) waves.shift();

    for (let i = 0; i < slots.length; i++) {
      const s = slots[i];
      if (s.state === 'active' && s.pulses.length < MAX_SLOT_PULSES) {
        s.pulses.push({ t: 0, speed: 0.78 + Math.random() * 0.14, dir: 1 });
      }
    }

    const pool = slots.filter(s => s.state === 'dormant' && !s.wake);
    const budget = Math.min(6, Math.max(0, 17 - countActive()), pool.length);
    const chosen = [];
    while (chosen.length < budget) {
      let best = null;
      let bestScore = -Infinity;
      for (let i = 0; i < pool.length; i++) {
        const c = pool[i];
        if (chosen.indexOf(c) !== -1) continue;
        let minSep = Math.PI;
        for (let k = 0; k < chosen.length; k++) {
          minSep = Math.min(minSep, angleDelta(c.angle, chosen[k].angle));
        }
        const score = minSep + Math.random() * 0.6;
        if (score > bestScore) {
          bestScore = score;
          best = c;
        }
      }
      if (!best) break;
      chosen.push(best);
    }
    for (let i = 0; i < chosen.length; i++) {
      chosen[i].wake = { wave, jitter: i * 0.035 };
      chosen[i].cooldown = 0;
    }

    ensureRunning();
  }

  function emitAmbientWave() {
    waves.push({ age: 0, duration: 2.8, rings: AMBIENT_RINGS, burst: false });
    if (waves.length > MAX_WAVES) waves.shift();
  }

  function slotGeometry(slot, cx, cy, minDim) {
    const floatX = reduced ? 0 : Math.cos(elapsed * slot.driftSpeed + slot.driftPhase) * 3.6 * slot.depth;
    const floatY = reduced ? 0 : Math.sin(elapsed * slot.driftSpeed * 0.83 + slot.driftPhase) * 3.6 * slot.depth;
    const parX = pointer.x * 8 * slot.depth;
    const parY = pointer.y * 8 * slot.depth;
    const extra = slot.state === 'evaporating' ? easeInOutSine(slot.stateTime / slot.evapDuration) * 9 : 0;

    const r = slot.radiusFactor * minDim + extra;
    const x = cx + Math.cos(slot.angle) * r + floatX + parX;
    const y = cy + Math.sin(slot.angle) * r + floatY + parY;
    const dx = x - cx;
    const dy = y - cy;
    const dist = Math.hypot(dx, dy) || 1;
    const bend = slot.bendSign * Math.min(20, dist * 0.09);
    return {
      x, y, cx, cy,
      ctrlX: cx + dx * 0.5 + (-dy / dist) * bend,
      ctrlY: cy + dy * 0.5 + (dx / dist) * bend,
      dist
    };
  }

  function quadPoint(g, t) {
    const mt = 1 - t;
    return {
      x: mt * mt * g.cx + 2 * mt * t * g.ctrlX + t * t * g.x,
      y: mt * mt * g.cy + 2 * mt * t * g.ctrlY + t * t * g.y
    };
  }

  function roundRectPath(x, y, w, h, r) {
    ctx.beginPath();
    ctx.moveTo(x + r, y);
    ctx.arcTo(x + w, y, x + w, y + h, r);
    ctx.arcTo(x + w, y + h, x, y + h, r);
    ctx.arcTo(x, y + h, x, y, r);
    ctx.arcTo(x, y, x + w, y, r);
    ctx.closePath();
  }

  function strokeApertureRing(cx, cy, r, segs, rot, channelPx) {
    if (r <= 1) return;
    const gap = Math.min(0.9, channelPx / r);
    const span = QUARTER - gap;
    const centers = segs === 2 ? [-Math.PI / 4, (3 * Math.PI) / 4] : [Math.PI / 4, (3 * Math.PI) / 4, (5 * Math.PI) / 4, (7 * Math.PI) / 4];
    ctx.beginPath();
    for (let i = 0; i < centers.length; i++) {
      const a0 = centers[i] - span / 2 + rot;
      const a1 = centers[i] + span / 2 + rot;
      ctx.moveTo(cx + Math.cos(a0) * r, cy + Math.sin(a0) * r);
      ctx.arc(cx, cy, r, a0, a1);
    }
    ctx.stroke();
  }

  function drawGlyph(glyph, x, y, size, color, alpha) {
    const s = size / 32;
    ctx.save();
    ctx.translate(x - 16 * s, y - 16 * s);
    ctx.scale(s, s);
    ctx.globalAlpha = alpha;
    ctx.strokeStyle = color;
    ctx.fillStyle = color;
    ctx.lineWidth = 2.1;
    ctx.lineCap = 'round';
    ctx.lineJoin = 'round';
    ctx.beginPath();

    if (glyph === 'Sim') {
      ctx.moveTo(5, 16);
      ctx.bezierCurveTo(9.5, 6, 13.5, 6, 16, 16);
      ctx.bezierCurveTo(18.5, 26, 22.5, 26, 27, 16);
      ctx.stroke();
    } else if (glyph === 'DRC') {
      ctx.moveTo(6, 23);
      ctx.lineTo(13, 23);
      ctx.lineTo(13, 16);
      ctx.lineTo(19, 16);
      ctx.lineTo(19, 9);
      ctx.lineTo(26, 9);
      ctx.stroke();
    } else if (glyph === 'PEX') {
      ctx.moveTo(4, 16);
      ctx.lineTo(7.5, 16);
      ctx.lineTo(9.5, 11);
      ctx.lineTo(12.5, 21);
      ctx.lineTo(15.5, 11);
      ctx.lineTo(17.5, 16);
      ctx.lineTo(20.5, 16);
      ctx.moveTo(20.5, 10);
      ctx.lineTo(20.5, 22);
      ctx.moveTo(24.5, 10);
      ctx.lineTo(24.5, 22);
      ctx.moveTo(24.5, 16);
      ctx.lineTo(28, 16);
      ctx.stroke();
    } else if (glyph === 'EM') {
      ctx.moveTo(13, 8);
      ctx.bezierCurveTo(5.5, 8, 5.5, 24, 13, 24);
      ctx.moveTo(19, 8);
      ctx.bezierCurveTo(26.5, 8, 26.5, 24, 19, 24);
      ctx.moveTo(16, 11);
      ctx.lineTo(16, 21);
      ctx.stroke();
    } else if (glyph === 'LVS') {
      ctx.moveTo(12.5, 13.5);
      ctx.lineTo(19.5, 13.5);
      ctx.moveTo(12.5, 18.5);
      ctx.lineTo(19.5, 18.5);
      ctx.stroke();
      ctx.lineWidth = 1.9;
      ctx.strokeRect(4.5, 12, 6, 8);
      ctx.strokeRect(21.5, 12, 6, 8);
    }
    ctx.restore();
  }

  function updateSimulation(dt) {
    elapsed += dt;

    const follow = Math.min(1, dt * 4.2);
    pointer.x += (pointer.targetX - pointer.x) * follow;
    pointer.y += (pointer.targetY - pointer.y) * follow;

    coreGlow = Math.max(0, coreGlow - dt * 0.85);

    for (let i = waves.length - 1; i >= 0; i--) {
      const w = waves[i];
      w.age += dt;
      const lastRing = w.rings[w.rings.length - 1];
      if (w.age >= w.duration + lastRing.delay) waves.splice(i, 1);
    }

    ambientTimer -= dt;
    if (ambientTimer <= 0) {
      emitAmbientWave();
      ambientTimer = 5.6 + Math.random() * 2.2;
    }

    for (let i = 0; i < slots.length; i++) {
      const s = slots[i];
      if (s.cooldown > 0) s.cooldown = Math.max(0, s.cooldown - dt);
      s.flash = Math.max(0, s.flash - dt * 2.2);

      if (s.wake) {
        const w = s.wake.wave;
        const live = waves.indexOf(w) !== -1;
        if (!live || (w.age > s.wake.jitter && waveRadiusFactor(w, w.rings[0]) >= s.radiusFactor - 0.02)) {
          activateSlot(s, false);
        }
        continue;
      }

      if (s.state === 'spawning') {
        s.stateTime += dt;
        if (s.stateTime >= s.spawnDuration) {
          s.state = 'active';
          s.stateTime = 0;
          s.pulses.push({ t: 0, speed: 0.62 + Math.random() * 0.12, dir: 1 });
        }
      } else if (s.state === 'active') {
        s.stateTime += dt;
        s.pulseTimer -= dt;
        if (!s.returnSent && s.stateTime > s.activeDuration * 0.62) {
          s.returnSent = true;
          s.pulses.push({ t: 0, speed: 0.6 + Math.random() * 0.1, dir: -1 });
        } else if (s.pulseTimer <= 0 && s.pulses.length < 2) {
          s.pulses.push({ t: 0, speed: 0.52 + Math.random() * 0.16, dir: 1 });
          s.pulseTimer = 1.5 + Math.random() * 1.5;
        }
        if (s.stateTime >= s.activeDuration) {
          s.state = 'evaporating';
          s.stateTime = 0;
        }
      } else if (s.state === 'evaporating') {
        s.stateTime += dt;
        if (s.stateTime >= s.evapDuration) {
          s.state = 'dormant';
          s.stateTime = 0;
          s.pulses = [];
          s.cooldown = 1.8 + Math.random() * 1.6;
        }
      }

      for (let p = s.pulses.length - 1; p >= 0; p--) {
        const pulse = s.pulses[p];
        pulse.t += dt * pulse.speed;
        if (pulse.t >= 1) {
          if (pulse.dir > 0) s.flash = 1;
          else coreGlow = Math.min(1, coreGlow + 0.32);
          s.pulses.splice(p, 1);
        }
      }
    }

    spawnCadenceTimer -= dt;
    const active = countActive();
    if (active < TARGET_ACTIVE_MIN && spawnCadenceTimer <= 0) {
      const c = pickDormantSlot();
      if (c) {
        activateSlot(c, false);
        spawnCadenceTimer = 0.45 + Math.random() * 0.35;
      }
    } else if (active < TARGET_ACTIVE_MAX && spawnCadenceTimer <= -1.3) {
      const c = pickDormantSlot();
      if (c) {
        activateSlot(c, false);
        spawnCadenceTimer = 0.9 + Math.random() * 0.7;
      }
    }
  }

  function breathValue() {
    return reduced ? 0 : Math.sin((elapsed / BREATH_PERIOD) * TAU);
  }

  function syncCore(breath) {
    if (coreBreath) {
      const scale = 1 + breath * 0.035 + coreGlow * 0.025;
      coreBreath.style.transform = `scale(${scale.toFixed(4)})`;
    }
    if (coreTrigger) {
      const g = Math.round(coreGlow * 200) / 200;
      if (g !== lastGlowWritten) {
        coreTrigger.style.setProperty('--glow', g.toFixed(3));
        lastGlowWritten = g;
      }
    }
  }

  function renderFrame() {
    ctx.clearRect(0, 0, width, height);

    const cx = width * 0.5;
    const cy = height * 0.5;
    const minDim = Math.min(width, height);
    const breath = breathValue();
    const coreHalo = Math.max(46, minDim * 0.1);
    const channel = minDim * 0.045;

    // 1. Ambient light field
    if (ambientGradient) {
      ctx.fillStyle = ambientGradient;
      ctx.fillRect(0, 0, width, height);
    }

    // 2. Whisper-quiet dual-orbit aperture reference guides
    ctx.lineCap = 'butt';
    ctx.lineWidth = 1;
    ctx.strokeStyle = `rgba(${RGB.cyan}, 0.065)`;
    strokeApertureRing(cx + pointer.x * 3, cy + pointer.y * 3, INNER_ORBIT * minDim, 4, 0, channel);
    ctx.strokeStyle = `rgba(${RGB.azure}, 0.07)`;
    strokeApertureRing(cx + pointer.x * 2, cy + pointer.y * 2, OUTER_ORBIT * minDim, 2, 0, channel);

    // 3. Dispatch waves (additive stack)
    for (let i = 0; i < waves.length; i++) {
      const w = waves[i];
      for (let k = 0; k < w.rings.length; k++) {
        const ring = w.rings[k];
        const p = (w.age - ring.delay) / w.duration;
        if (p <= 0 || p >= 1) continue;
        const r = waveRadiusFactor(w, ring) * minDim;
        const fadeIn = clamp(p * 9, 0, 1);
        const a = ring.alpha * fadeIn * Math.pow(1 - p, 1.6);
        if (a <= 0.004) continue;
        ctx.strokeStyle = `rgba(${RGB[ring.tone]}, ${a.toFixed(3)})`;
        ctx.lineWidth = ring.width * (1 - p * 0.45);
        strokeApertureRing(cx, cy, r, ring.segs, easeOutQuart(p) * ring.twist, channel * (0.7 + p * 0.5));
      }
      if (w.burst && w.age < 0.72) {
        const q = w.age / 0.72;
        drawSprite(SPRITES.cyan, cx, cy, coreHalo * (1.2 + q * 1.7), 0.30 * (1 - q) * (1 - q));
      }
    }

    // 4. Geometry for every slot
    const geo = new Array(slots.length);
    for (let i = 0; i < slots.length; i++) geo[i] = slotGeometry(slots[i], cx, cy, minDim);

    // 5. Dormant anchors: tiny twinkling diamonds
    for (let i = 0; i < slots.length; i++) {
      const s = slots[i];
      if (s.state !== 'dormant' || s.wake) continue;
      const g = geo[i];
      const tw = reduced ? 0.16 : 0.095 + 0.07 * Math.sin(elapsed * 1.1 + s.driftPhase);
      const d = 2.1 * s.depth;
      ctx.fillStyle = `rgba(${s.ring === 0 ? RGB.cyan : RGB.azure}, ${tw.toFixed(3)})`;
      ctx.beginPath();
      ctx.moveTo(g.x, g.y - d);
      ctx.lineTo(g.x + d, g.y);
      ctx.lineTo(g.x, g.y + d);
      ctx.lineTo(g.x - d, g.y);
      ctx.closePath();
      ctx.fill();
    }

    // 6. Luminous links and outbound/return light pulses
    const baseStart = coreHalo * 0.66;
    ctx.lineCap = 'round';
    for (let i = 0; i < slots.length; i++) {
      const s = slots[i];
      if (s.state === 'dormant') continue;
      const g = geo[i];
      const accent = RGB[s.tone];

      let reach = 1;
      let alpha = 1;
      let release = 0;
      if (s.state === 'spawning') {
        const p = s.stateTime / s.spawnDuration;
        reach = easeOutCubic(p / 0.62);
        alpha = easeInOutSine(p / 0.5);
      } else if (s.state === 'evaporating') {
        const p = s.stateTime / s.evapDuration;
        release = easeInOutSine(p / 0.75);
        alpha = 1 - easeInOutSine(p);
      }
      if (alpha <= 0.01 || reach <= 0.02) continue;

      const t0 = clamp(baseStart / g.dist, 0.06, 0.4);
      const startT = t0 + (1 - t0) * release;
      const endT = t0 + (1 - t0) * reach;
      if (endT - startT < 0.01) continue;

      const span = endT - startT;
      ctx.beginPath();
      for (let k = 0; k <= LINK_STEPS; k++) {
        const pt = quadPoint(g, startT + (span * k) / LINK_STEPS);
        linkCoords[k * 2] = pt.x;
        linkCoords[k * 2 + 1] = pt.y;
        if (k === 0) ctx.moveTo(pt.x, pt.y);
        else ctx.lineTo(pt.x, pt.y);
      }
      ctx.strokeStyle = `rgba(${accent}, ${(0.09 * alpha).toFixed(3)})`;
      ctx.lineWidth = 4.4 * s.depth;
      ctx.stroke();

      ctx.strokeStyle = `rgba(${accent}, ${(0.35 * alpha).toFixed(3)})`;
      ctx.lineWidth = 1.15 * s.depth;
      ctx.stroke();

      const innerSteps = LINK_STEPS >> 1;
      ctx.beginPath();
      ctx.moveTo(linkCoords[0], linkCoords[1]);
      for (let k = 1; k <= innerSteps; k++) {
        ctx.lineTo(linkCoords[k * 2], linkCoords[k * 2 + 1]);
      }
      ctx.strokeStyle = `rgba(${RGB.cyan}, ${((s.tone === 'cyan' ? 0.18 : 0.24) * alpha).toFixed(3)})`;
      ctx.lineWidth = 1.15 * s.depth;
      ctx.stroke();

      for (let p = 0; p < s.pulses.length; p++) {
        const pulse = s.pulses[p];
        const raw = pulse.dir > 0 ? pulse.t : 1 - pulse.t;
        const ct = t0 + raw * (1 - t0);
        if (ct < startT || ct > endT) continue;
        const head = quadPoint(g, ct);
        const tail = quadPoint(g, clamp(ct - pulse.dir * 0.12, t0, 1));
        const edge = reduced ? 0.75 : Math.sin(clamp(pulse.t, 0, 1) * Math.PI);
        const pa = alpha * edge;
        if (pa <= 0.02) continue;
        const outTone = s.tone === 'azure' ? 'azure' : 'cyan';
        const pTone = pulse.dir > 0 ? outTone : 'amber';
        const pRgb = RGB[pTone];
        const midX = (tail.x + head.x) * 0.5;
        const midY = (tail.y + head.y) * 0.5;

        ctx.strokeStyle = `rgba(${pRgb}, ${(0.24 * pa).toFixed(3)})`;
        ctx.lineWidth = 1.6 * s.depth;
        ctx.beginPath();
        ctx.moveTo(tail.x, tail.y);
        ctx.lineTo(head.x, head.y);
        ctx.stroke();

        ctx.strokeStyle = `rgba(${pRgb}, ${(0.68 * pa).toFixed(3)})`;
        ctx.lineWidth = 2.2 * s.depth;
        ctx.beginPath();
        ctx.moveTo(midX, midY);
        ctx.lineTo(head.x, head.y);
        ctx.stroke();

        drawSprite(SPRITES[pTone], head.x, head.y, 7.5 * s.depth, 0.48 * pa);
        ctx.fillStyle = `rgba(${RGB.white}, ${(0.95 * pa).toFixed(3)})`;
        ctx.beginPath();
        ctx.arc(head.x, head.y, 1.7 * s.depth, 0, TAU);
        ctx.fill();
      }
    }

    // 7. Multi-layer breathing core halo: cool P5 cyan/azure outer mist + rich warm P5 amber heart
    const haloR = coreHalo * (1.06 + breath * 0.045 + coreGlow * 0.3);
    drawSprite(SPRITES.cyan, cx, cy, haloR * 1.65, 0.16 + coreGlow * 0.16);
    drawSprite(SPRITES.azure, cx, cy, haloR * 1.25, 0.09 + coreGlow * 0.10);
    drawSprite(SPRITES.amber, cx, cy, haloR * 0.88, 0.30 + breath * 0.04 + coreGlow * 0.34);
    drawSprite(SPRITES.amber, cx, cy, haloR * 0.48, 0.22 + coreGlow * 0.26);

    // 8. Dark-glass compute microchips
    const baseHalf = clamp(minDim * 0.035, 14, 21);
    for (let i = 0; i < slots.length; i++) {
      const s = slots[i];
      if (s.state === 'dormant') continue;
      const g = geo[i];
      const accentRgb = RGB[s.tone];
      const accentHex = HEX[s.tone];

      let alpha = 1;
      let scale = 1;
      let birth = -1;
      let rimVisible = 1;

      if (s.state === 'spawning') {
        const q = clamp((s.stateTime / s.spawnDuration - 0.36) / 0.64, 0, 1);
        alpha = easeOutCubic(q);
        scale = 0.7 + 0.3 * easeOutBack(q);
        birth = q;
      } else if (s.state === 'active') {
        scale = 1 + (reduced ? 0 : Math.sin(elapsed * 2 + s.driftPhase) * 0.022);
      } else {
        const p = clamp(s.stateTime / s.evapDuration, 0, 1);
        alpha = 1 - easeInOutSine((p - 0.12) / 0.88);
        scale = 1 - 0.12 * easeInOutSine(p);
        rimVisible = 1 - easeInOutSine(p / 0.85);
      }
      if (alpha <= 0.01) continue;

      const h = baseHalf * s.depth * scale;
      const corner = h * 0.46;

      drawSprite(SPRITES[s.tone], g.x, g.y, h * 2.9, (0.2 + s.flash * 0.22) * alpha);

      if (birth > 0 && birth < 1) {
        const rh = h * (1 + easeOutCubic(birth) * 0.9);
        ctx.strokeStyle = `rgba(${accentRgb}, ${((1 - birth) * 0.44).toFixed(3)})`;
        ctx.lineWidth = 1.1;
        roundRectPath(g.x - rh, g.y - rh, rh * 2, rh * 2, corner * (rh / h));
        ctx.stroke();
      }

      ctx.globalAlpha = alpha;
      ctx.fillStyle = NODE_BODY;
      roundRectPath(g.x - h, g.y - h, h * 2, h * 2, corner);
      ctx.fill();
      ctx.fillStyle = `rgba(${accentRgb}, ${(0.07 + s.flash * 0.07).toFixed(3)})`;
      ctx.fill();

      if (rimVisible > 0.01) {
        ctx.strokeStyle = `rgba(${accentRgb}, ${(0.52 * s.depth + s.flash * 0.35).toFixed(3)})`;
        ctx.lineWidth = 1.15;
        if (rimVisible < 1) {
          const perim = 8 * h - (8 - TAU) * corner;
          ctx.setLineDash([perim * rimVisible, perim]);
          ctx.lineDashOffset = -perim * (1 - rimVisible) * 0.5;
        }
        ctx.stroke();
        if (rimVisible < 1) {
          ctx.setLineDash([]);
          ctx.lineDashOffset = 0;
        }
      }
      ctx.globalAlpha = 1;

      drawGlyph(s.glyph, g.x, g.y, h * 1.34, accentHex, alpha * 0.95);
    }

    syncCore(breath);
  }

  function isStageVisible() {
    if (stage.isConnected === false) return false;
    const rect = stage.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) return false;
    const vh = window.innerHeight || document.documentElement.clientHeight || 0;
    const vw = window.innerWidth || document.documentElement.clientWidth || 0;
    if (vh <= 0 || vw <= 0) return false;
    return rect.bottom > 0 && rect.top < vh && rect.right > 0 && rect.left < vw;
  }

  function shouldRun() {
    return !reduced && inView && !document.hidden;
  }

  function resizeCanvas() {
    const rect = stage.getBoundingClientRect();
    if (!rect.width || !rect.height) return;
    width = rect.width;
    height = rect.height;
    dpr = Math.min(window.devicePixelRatio || 1, MAX_DPR);
    canvas.width = Math.round(width * dpr);
    canvas.height = Math.round(height * dpr);
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);

    const minDim = Math.min(width, height);
    ambientGradient = ctx.createRadialGradient(width / 2, height / 2, 6, width / 2, height / 2, minDim * 0.48);
    ambientGradient.addColorStop(0, 'rgba(0, 212, 255, 0.10)');
    ambientGradient.addColorStop(0.34, 'rgba(43, 149, 255, 0.045)');
    ambientGradient.addColorStop(0.68, 'rgba(255, 159, 28, 0.016)');
    ambientGradient.addColorStop(1, 'rgba(9, 14, 20, 0)');

    if (reduced || rafId === null) renderFrame();
  }

  function scheduleFrame() {
    if (rafId !== null) return;
    rafId = window.requestAnimationFrame(tick);
  }

  function tick(ts) {
    rafId = null;
    if (!shouldRun()) return;
    const now = typeof ts === 'number' && Number.isFinite(ts) ? ts : performance.now();
    if (lastFrameTs !== null) {
      const elapsedMs = now - lastFrameTs;
      if (elapsedMs >= 0 && elapsedMs < MIN_FRAME_MS) {
        scheduleFrame();
        return;
      }
    }
    const dt = lastFrameTs === null ? 0 : clamp((now - lastFrameTs) / 1000, 0, 0.05);
    lastFrameTs = now;
    try {
      updateSimulation(dt);
      renderFrame();
      frameErrors = 0;
    } catch (_) {
      frameErrors += 1;
      try {
        ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
        ctx.globalAlpha = 1;
        ctx.setLineDash([]);
        ctx.lineDashOffset = 0;
      } catch (__) {}
      if (frameErrors >= MAX_FRAME_ERRORS) {
        lastFrameTs = null;
        return;
      }
    }
    if (shouldRun()) scheduleFrame();
  }

  function startLoop() {
    if (rafId !== null || !shouldRun()) return;
    lastFrameTs = null;
    frameErrors = 0;
    scheduleFrame();
  }

  function stopLoop() {
    if (rafId !== null) {
      window.cancelAnimationFrame(rafId);
      rafId = null;
    }
    lastFrameTs = null;
  }

  function ensureRunning() {
    if (reduced || document.hidden) {
      stopLoop();
      return;
    }
    inView = isStageVisible();
    if (!inView) {
      stopLoop();
      return;
    }
    if (width <= 0 || height <= 0 || canvas.width === 0 || canvas.height === 0) {
      resizeCanvas();
    }
    startLoop();
  }

  if (coreTrigger) {
    coreTrigger.addEventListener('click', summonBurst);
    coreTrigger.addEventListener('animationend', () => coreTrigger.classList.remove('is-bursting'));
  }

  stage.addEventListener('pointermove', e => {
    if (reduced || e.pointerType === 'touch') return;
    const rect = stage.getBoundingClientRect();
    if (!rect.width || !rect.height) return;
    pointer.targetX = clamp(((e.clientX - rect.left) / rect.width - 0.5) * 2, -1, 1);
    pointer.targetY = clamp(((e.clientY - rect.top) / rect.height - 0.5) * 2, -1, 1);
    if (rafId === null) ensureRunning();
  });
  stage.addEventListener('pointerleave', () => {
    pointer.targetX = 0;
    pointer.targetY = 0;
  });

  function onMotionChange(e) {
    reduced = e.matches;
    if (reduced) {
      stopLoop();
      pointer.x = pointer.y = pointer.targetX = pointer.targetY = 0;
      coreGlow = 0;
      configureStaticSwarm(staticPreset);
      renderFrame();
    } else {
      seedInitialSwarm();
      ensureRunning();
    }
  }
  if (typeof motionQuery.addEventListener === 'function') {
    motionQuery.addEventListener('change', onMotionChange);
  } else if (typeof motionQuery.addListener === 'function') {
    motionQuery.addListener(onMotionChange);
  }

  document.addEventListener('visibilitychange', () => {
    if (document.hidden) stopLoop();
    else ensureRunning();
  });
  window.addEventListener('pageshow', ensureRunning);
  window.addEventListener('focus', ensureRunning);
  window.addEventListener('hashchange', ensureRunning);

  canvas.addEventListener('contextlost', e => {
    e.preventDefault();
    stopLoop();
  });
  canvas.addEventListener('contextrestored', () => {
    resizeCanvas();
    ensureRunning();
  });

  if (typeof IntersectionObserver === 'function') {
    new IntersectionObserver(entries => {
      if (!entries || !entries.length) return;
      const entry = entries[entries.length - 1];
      inView = Boolean(entry.isIntersecting) || isStageVisible();
      if (inView) {
        if (!reduced && !document.hidden) {
          if (width <= 0 || height <= 0 || canvas.width === 0 || canvas.height === 0) resizeCanvas();
          startLoop();
        }
      } else {
        stopLoop();
      }
    }).observe(stage);
  }
  if (typeof ResizeObserver === 'function') {
    new ResizeObserver(() => {
      resizeCanvas();
      ensureRunning();
    }).observe(stage);
  }
  window.addEventListener('resize', () => {
    resizeCanvas();
    ensureRunning();
  });

  if (reduced) configureStaticSwarm(0);
  else seedInitialSwarm();
  resizeCanvas();
  ensureRunning();
})();
