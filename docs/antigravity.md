# Antigravity CLI model and reasoning options

With `type = "antigravity"` in `[projects.agent]`, set these values in
`[projects.agent.options]`:

| Option | Meaning |
| --- | --- |
| `model` | Model ID or display label, passed as `--model` when the installed `agy` accepts that flag. Choose a value from your installed `agy models` and subscription; omit it to use the CLI default. |
| `reasoning_effort` | Optional reasoning level, passed as `--effort` when the installed `agy` accepts it. The allowed values are read from `agy --help` (agy 1.4.9 lists `low`, `medium`, `high`, `xhigh`, `max`). Orchestrator models do not take a separate effort setting. |
| `orchestrator_planner` | Optional planner model for Orchestrator. |
| `orchestrator_executor` | Optional executor model for Orchestrator. |

Recent releases of `agy models` expose pairs of model ID and display label
separated by a tab. When cc-connect cannot read a model catalog, you can still
enter a model name with `/model <name>`; the Antigravity CLI validates it when
the next turn starts.
