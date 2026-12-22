import type { GlobalProvider, ProviderModel, ProviderPreset } from '@/api/providers';

/** What one agent uses of a provider. */
export type AgentConfigEntry = { base_url: string; model: string; models: ProviderModel[]; wire_api?: string };

/** A provider keeps the values of its first agent, and for the others only what differs. This gives each agent its own. */
export function buildPerAgentConfigs(form: GlobalProvider): Record<string, AgentConfigEntry> {
  const agents = form.agent_types || [];
  const result: Record<string, AgentConfigEntry> = {};
  for (const at of agents) {
    result[at] = {
      base_url: form.endpoints?.[at] || form.base_url || '',
      model: form.agent_models?.[at] || form.model || '',
      models: form.agent_model_lists?.[at] || form.models || [],
      wire_api: at === 'codex' ? form.codex?.wire_api || '' : undefined,
    };
  }
  return result;
}

/** The other way round, for saving. */
export function mergePerAgentToForm(form: GlobalProvider, configs: Record<string, AgentConfigEntry>): GlobalProvider {
  const agents = Object.keys(configs);
  if (agents.length === 0) return form;

  const first = agents[0];
  const base = configs[first];
  const endpoints: Record<string, string> = {};
  const agentModels: Record<string, string> = {};
  const agentModelLists: Record<string, ProviderModel[]> = {};
  let codex: GlobalProvider['codex'];

  for (const at of agents) {
    const cfg = configs[at];
    if (at !== first) {
      if (cfg.base_url && cfg.base_url !== base.base_url) endpoints[at] = cfg.base_url;
      if (cfg.model && cfg.model !== base.model) agentModels[at] = cfg.model;
      const modelsStr = JSON.stringify(cfg.models);
      const baseModelsStr = JSON.stringify(base.models);
      if (cfg.models.length > 0 && modelsStr !== baseModelsStr) agentModelLists[at] = cfg.models;
    }
    if (at === 'codex' && cfg.wire_api) {
      codex = { wire_api: cfg.wire_api };
    }
  }

  return {
    ...form,
    base_url: base.base_url,
    model: base.model,
    models: base.models.length > 0 ? base.models : undefined,
    endpoints: Object.keys(endpoints).length ? endpoints : undefined,
    agent_models: Object.keys(agentModels).length ? agentModels : undefined,
    agent_model_lists: Object.keys(agentModelLists).length ? agentModelLists : undefined,
    codex: codex || undefined,
  };
}

/** The form for a new provider, filled in from a suggestion. */
export function fromPreset(preset: ProviderPreset): GlobalProvider {
  const agentTypes = Object.keys(preset.agents || {});
  const firstAt = agentTypes[0] || 'claudecode';
  const firstAc = preset.agents?.[firstAt];

  const endpoints: Record<string, string> = {};
  const agentModels: Record<string, string> = {};
  const agentModelLists: Record<string, ProviderModel[]> = {};
  let codex: GlobalProvider['codex'];

  for (const [at, cfg] of Object.entries(preset.agents || {})) {
    if (at !== firstAt && cfg.base_url) endpoints[at] = cfg.base_url;
    if (at !== firstAt && cfg.model) agentModels[at] = cfg.model;
    const models = cfg.models?.map(m => ({ model: m }));
    if (models?.length && at !== firstAt) agentModelLists[at] = models;
    if (at === 'codex' && cfg.codex_config?.wire_api) {
      codex = { wire_api: cfg.codex_config.wire_api, http_headers: cfg.codex_config.http_headers };
    }
  }

  return {
    name: preset.name,
    base_url: firstAc?.base_url || '',
    model: firstAc?.model || '',
    thinking: preset.thinking || '',
    models: firstAc?.models?.map(m => ({ model: m })),
    agent_types: agentTypes,
    endpoints: Object.keys(endpoints).length ? endpoints : undefined,
    agent_models: Object.keys(agentModels).length ? agentModels : undefined,
    agent_model_lists: Object.keys(agentModelLists).length ? agentModelLists : undefined,
    codex,
  };
}
