/** The chat apps that can be added in the web UI. */
export const platformOptions = [
  { key: 'feishu', label: 'Feishu / Lark' },
  { key: 'weixin', label: 'WeChat' },
  { key: 'telegram', label: 'Telegram' },
  { key: 'discord', label: 'Discord' },
  { key: 'slack', label: 'Slack' },
  { key: 'dingtalk', label: 'DingTalk' },
  { key: 'wecom', label: 'WeChat Work' },
  { key: 'qq', label: 'QQ (OneBot)' },
  { key: 'qqbot', label: 'QQ Bot (Official)' },
  { key: 'yuanbao', label: 'Yuanbao' },
  { key: 'line', label: 'LINE' },
  { key: 'weibo', label: 'Weibo (微博)' },
  { key: 'tuitui', label: 'TuiTui (推推)' },
  { key: 'cloud_web', label: 'Cloud Web (自建 IM)' },
];

/** Whether it is connected with a QR code instead of a form. */
export const isScanned = (type: string) => type === 'feishu' || type === 'lark' || type === 'weixin';
