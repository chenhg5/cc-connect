const agents: Record<string, string> = {
  acp: 'ACP',
  antigravity: 'Antigravity CLI',
  claudecode: 'Claude Code',
  codex: 'Codex',
  copilot: 'GitHub Copilot',
  cursor: 'Cursor',
  devin: 'Devin',
  droid: 'Droid',
  gemini: 'Gemini CLI',
  iflow: 'iFlow',
  kimi: 'Kimi',
  opencode: 'OpenCode',
  pi: 'Pi',
  qoder: 'Qoder',
};

const apps: Record<string, string> = {
  bridge: 'Web',
  cloud_web: 'Cloud Web',
  dingtalk: 'DingTalk',
  discord: 'Discord',
  feishu: 'Feishu',
  googlechat: 'Google Chat',
  lark: 'Lark',
  line: 'LINE',
  matrix: 'Matrix',
  qq: 'QQ',
  qqbot: 'QQ Bot',
  slack: 'Slack',
  telegram: 'Telegram',
  tuitui: 'TuiTui',
  webex: 'Webex',
  wecom: 'WeChat Work',
  weibo: 'Weibo',
  weixin: 'WeChat',
  yuanbao: 'Yuanbao',
};

/** The name people know. A type that isn't listed here keeps the name it has in the config. */
export const agentName = (type: string) => agents[type] ?? type;
export const appName = (type: string) => apps[type] ?? type;

/** The platform behind the chats of this web UI, which isn't a chat app that someone connected. */
export const isChatApp = (type: string) => type !== 'bridge';
