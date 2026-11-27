# 3. Routes merged into a copy of the gateway's config

Status: accepted

## Context

llm-gateway reads one JSON file and reloads it on SIGHUP. Each model the
operator runs needs a provider entry and one or more aliases in that file.
The rest of the file, such as API keys, hosted providers, limits and the
personal-data mode, belongs to whoever runs the gateway.

## Decision

- A person writes the **base config** in a ConfigMap.
- The operator writes the **merged config** to a second ConfigMap: the base,
  plus a provider named `<namespace>-<name>` with `local: true` per model,
  plus each alias pointing at that provider first and the model's fallback
  targets after it.
- The operator **rolls the gateway** by setting a hash of the merged config
  on its pod template. The gateway shuts down gracefully, so a rollout drops
  no requests.

## Conflict rules

A route is applied whole or not at all, and the outcome is the
`GatewayRoute` condition on the resource:

| Situation | Outcome |
|---|---|
| Alias already in the base config | `AliasInBaseConfig`: the person's config wins |
| Alias claimed by another LLMDeployment | `AliasTaken`: the older resource wins |
| Fallback provider not in the base config | `UnknownFallbackProvider` |
| Provider name taken in the base config | `ProviderNameTaken` |

Oldest wins because it is stable: creating a new resource can never take
traffic away from one that already serves it.

## Alternatives considered

- **Editing the gateway's ConfigMap in place.** Two writers on one key
  means one of them overwrites the other, and the person's edits would be
  lost on the next reconcile.
- **A file per route and an include directive in the gateway.** Cleaner,
  but needs a gateway change and file watching. Worth doing once the
  gateway grows dynamic config; the operator's output would not change
  shape.
- **SIGHUP instead of a rollout.** The gateway supports it, but sending a
  signal into another pod needs `pods/exec` RBAC, which is far broader than
  patching one annotation on one Deployment.
