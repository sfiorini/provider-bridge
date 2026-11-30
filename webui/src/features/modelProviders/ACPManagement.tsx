import { useEffect, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { MaterialOutlinedButton } from "../../components/MaterialButton";
import { MaterialOutlinedTextField } from "../../components/MaterialTextField";
import { MaterialSelect } from "../../components/MaterialSelect";
import { getConfigGraph } from "../../rpc/configGraph";
import { ApiError, apiFetch } from "../../rpc/http";
import { queryKeys } from "../../rpc/queryKeys";
import type { ConfigGraph } from "../../rpc/types";
import { usePatchConfigGraph } from "../configGraph/useConfigGraph";

type Option = { value: string; name?: string };
type Discovery = { probe: { modelOptions: Option[] | null; prompt?: { outcome: string; error?: { message?: string } } }; disappeared?: string[] };

export function ACPManagement({ graph }: { graph: ConfigGraph }) {
  const providers = graph.resources.filter(r => r.kind === "provider" && r.value.protocol === "acp");
  const [provider, setProvider] = useState("");
  const [fields, setFields] = useState<Record<string, string>>({ profile_id: "opencode" });
  const [secret, setSecret] = useState("");
  const [discovery, setDiscovery] = useState<Discovery | null>(null);
  const [option, setOption] = useState("");
  const [message, setMessage] = useState("");
  const [busy, setBusy] = useState(false);
  const [revision, setRevision] = useState(graph.revision);
  useEffect(() => { setRevision(graph.revision); }, [graph.revision]);
  const queryClient = useQueryClient();
  const patch = usePatchConfigGraph();
  const selected = providers.find(p => p.id === provider);
  const acp = selected?.value.acp as Record<string, unknown> | undefined;
  const runner = typeof acp?.runner_id === "string" ? acp.runner_id : "";
  const currentKey = provider || fields.provider || "";
  const offers = graph.resources.filter(r => r.kind === "provider_offer" && r.id.startsWith(`${provider}/`));
  const options = discovery?.probe.modelOptions ?? [];
  const advertised = new Set(options.map(o => o.value));
  const disappeared = discovery && Array.isArray(discovery.probe.modelOptions) ? offers.filter(o => o.value.enabled !== false && typeof o.value.upstream_name === "string" && o.value.upstream_name && !advertised.has(o.value.upstream_name)).map(o => o.value.upstream_name as string).sort() : [];
  const update = (key: string, value: string) => setFields(current => ({ ...current, [key]: value }));
  const refreshGraph = async () => { const before = queryClient.getQueryData<ConfigGraph>(queryKeys.configGraph); const fresh = await getConfigGraph(); const current = queryClient.getQueryData<ConfigGraph>(queryKeys.configGraph); const newest = current && current !== before ? current : fresh; queryClient.setQueryData(queryKeys.configGraph, newest); setRevision(newest.revision); return newest; };
  const [refreshRequired, setRefreshRequired] = useState(false);
  const refreshAfterSuccess = async (success: string) => { try { await refreshGraph(); setRefreshRequired(false); setMessage(success); } catch { setRefreshRequired(true); setMessage(`${success} Graph refresh failed; refresh before making further changes.`); } };
  const bound = typeof acp?.credential_instance === "string" && !!acp.credential_instance && typeof acp?.profile_id === "string" && !!acp.profile_id && typeof acp?.credential_version === "number" && acp.credential_version > 0;
  const run = async (action: () => Promise<void>) => {
    setBusy(true); setMessage("");
    try { await action(); } catch (error) { setMessage(error instanceof Error ? error.message : "Request failed."); }
    finally { setBusy(false); }
  };
  const lifecycleError = async (error: unknown, key: string) => {
    const raw = error instanceof ApiError && error.raw && typeof error.raw === "object" ? error.raw as Record<string, unknown> : {};
    const status = typeof raw.status === "string" ? raw.status : "";
    const ambiguous = !(error instanceof ApiError) || error.status >= 500;
    let fresh: ConfigGraph;
    try { fresh = await refreshGraph(); } catch { setRefreshRequired(true); setMessage(`Could not refresh the graph. ${status ? `Server status: ${status}. ` : ""}${ambiguous ? "The outcome may have committed. Inspect the graph and credential status before retrying. " : ""}${error instanceof Error ? error.message : "Request failed."}`); return; }
    if (fresh.resources.some(r => r.kind === "provider" && r.id === key && r.value.protocol === "acp")) setProvider(key);
    if (status === "unbound" || status === "revoked_pending_runner") {
      setProvider(key);
      setMessage(`Server status: ${status}. The graph was changed; runner reconciliation is pending. ${typeof raw.note === "string" ? raw.note : ""} ${typeof raw.error === "string" ? raw.error : ""}`);
    } else {
      setMessage(`${error instanceof Error ? error.message : "Request failed."}${ambiguous ? " The outcome may have committed. Inspect the refreshed graph and credential status before retrying." : error instanceof ApiError && error.status === 409 ? " Graph refreshed; review and retry your changes." : ""}`);
    }
  };
  const credential = (operation: "enroll" | "rotate") => run(async () => {
    try {
      const creation = provider ? {} : Object.fromEntries(["profile_id", "instance_id", "runner_id", "address", "server_name", "ca_file", "cert_file", "key_file", "bridge_id"].map(k => [k, fields[k] || ""]));
      await apiFetch(`/acp/providers/${encodeURIComponent(currentKey)}/${operation}`, { method: "POST", body: { ...creation, base_revision: revision, auth_method: "api-key", secret } });
      setProvider(currentKey); setSecret(""); await refreshAfterSuccess("Credential verified and saved.");
    } catch (error) {
      if (!(error instanceof ApiError && error.status === 409)) setSecret("");
      await lifecycleError(error, currentKey);
    }
  });
  const probe = () => run(async () => {
    if (!bound) { setMessage("Enroll a credential before testing this provider."); return; }
    if (providers.filter(p => (p.value.acp as Record<string, unknown> | undefined)?.runner_id === runner).length > 1) { setMessage("Cannot safely test providers sharing a runner until provider-scoped discovery is available."); return; }
    const result = await apiFetch<Discovery>(`/acp/runners/${encodeURIComponent(runner)}/probe`, { method: "POST", body: { instanceId: acp?.credential_instance || "", profileId: acp?.profile_id || "", credentialVersion: acp?.credential_version || 0, prompt: "Reply with exactly: OK" } });
    setDiscovery(result);
    setMessage(result.probe.prompt?.outcome === "success" ? "Authentication test succeeded." : `Authentication test: ${result.probe.prompt?.error?.message || result.probe.prompt?.outcome || "no result"}`);
  });
  const toggle = (id: string, enabled: boolean) => run(async () => {
    const response = await patch.mutateAsync({ baseRevision: graph.revision, changes: [{ kind: "provider_offer", id, field: "enabled", value: enabled }] });
    setMessage(response.result === "committed" || response.result === "restartRequired" ? "Offer updated." : `${response.result}: ${response.errors?.map(e => e.message).join(", ") || "Reload and try again."}`);
  });
  const field = (key: string, label: string) => <MaterialOutlinedTextField key={key} label={label} value={fields[key] || ""} disabled={busy} onInput={value => update(key, value)} />;
  return <section className="resource-section" aria-label="ACP management">
    <h2>ACP management</h2>
    <p>Enroll an installed OpenCode profile using a write-only API key. Enrollment tests the key before saving it. ACP requests cannot carry tools, history, system instructions, sampling controls or structured output; Messages requires verified token limits.</p>
    <MaterialSelect label="ACP provider" disabled={busy} value={provider} onChange={value => { if (busy) return; setProvider(value); setOption(""); setDiscovery(null); setMessage(""); setRevision(graph.revision); setSecret(""); }} options={[{ value: "", label: "New ACP provider" }, ...providers.map(p => ({ value: p.id, label: p.id }))]} />
    {!provider && <div className="acp-fields">
      {field("provider", "Provider ID")}{field("profile_id", "Installed profile ID")}{field("instance_id", "Credential instance ID")}{field("runner_id", "Runner ID")}{field("address", "Runner address")}{field("server_name", "TLS server name")}{field("ca_file", "CA file")}{field("cert_file", "Client certificate file")}{field("key_file", "Client key file")}{field("bridge_id", "Bridge identity")}
    </div>}
    <MaterialOutlinedTextField label="API key" type="password" value={secret} onInput={setSecret} autoComplete="off" />{" "}
    <MaterialOutlinedButton disabled={busy || refreshRequired || !currentKey || !secret} onClick={() => credential(provider ? "rotate" : "enroll")}>{provider ? "Rotate key" : "Enroll and test key"}</MaterialOutlinedButton>{" "}
    {refreshRequired && <MaterialOutlinedButton disabled={busy} onClick={() => run(async () => { await refreshGraph(); setRefreshRequired(false); setMessage("Graph refreshed."); })}>Refresh graph</MaterialOutlinedButton>}
    {provider && <>
      <MaterialOutlinedButton disabled={busy || refreshRequired || !secret} onClick={() => credential("enroll")}>Enroll key</MaterialOutlinedButton>{" "}
      <MaterialOutlinedButton disabled={busy} onClick={() => run(async () => { const result = await apiFetch<{ instances: unknown[] }>(`/acp/providers/${encodeURIComponent(provider)}/credential`); setMessage(`Credential status: ${JSON.stringify(result.instances)}`); })}>Credential status</MaterialOutlinedButton>{" "}
      <MaterialOutlinedButton disabled={busy || !runner} onClick={() => run(async () => { const result = await apiFetch<{ profiles: { id: string; authMethods: string[] }[] }>(`/acp/runners/${encodeURIComponent(runner)}/profiles`); setMessage(`Installed profiles: ${result.profiles.map(p => `${p.id} (${p.authMethods.join(", ")})`).join(", ") || "none"}`); })}>Installed profiles</MaterialOutlinedButton>{" "}
      <MaterialOutlinedButton disabled={busy || !runner || !bound} onClick={probe}>Test and discover</MaterialOutlinedButton>{" "}
      <MaterialOutlinedButton disabled={busy || refreshRequired} onClick={() => run(async () => { try { await apiFetch(`/acp/providers/${encodeURIComponent(provider)}/revoke`, { method: "POST", body: { base_revision: revision } }); await refreshAfterSuccess("Credential revoked."); } catch (error) { await lifecycleError(error, provider); } })}>Revoke key</MaterialOutlinedButton>
      <h3>Enabled offers</h3>
      <ul>{offers.map(o => <li key={o.id}>{o.id} — {o.value.enabled === false ? "disabled" : "enabled"}{" "}<MaterialOutlinedButton disabled={busy || refreshRequired} onClick={() => toggle(o.id, o.value.enabled === false)}>{o.value.enabled === false ? "Enable" : "Disable"}</MaterialOutlinedButton></li>)}</ul>
      {discovery && <><h3>Discovered offers</h3>{!Array.isArray(discovery.probe.modelOptions) && <p>Model discovery is unavailable; existing selections are unchanged.</p>}{disappeared.length ? <p role="alert">Previously enabled offers no longer discovered: {disappeared.join(", ")}</p> : null}<ul>{options.map(o => <li key={o.value}>{o.name || o.value} ({o.value})</li>)}</ul></>}
      {discovery && <MaterialSelect label="Discovered model" value={option} onChange={setOption} options={[{ value: "", label: "Choose a model" }, ...options.map(o => ({ value: o.value, label: o.name || o.value }))]} />}
      <MaterialOutlinedTextField label="Exact model option" value={option} onInput={setOption} />{" "}
      <MaterialOutlinedButton disabled={busy || refreshRequired || !option.trim()} onClick={() => run(async () => { try { await apiFetch(`/acp/providers/${encodeURIComponent(provider)}/offers`, { method: "POST", body: { model_option: option } }); setOption(""); await refreshAfterSuccess("Offer verified and enabled."); } catch (error) { await lifecycleError(error, provider); } })}>Verify and enable offer</MaterialOutlinedButton>
    </>}
    {message && <p role="status">{message}</p>}
  </section>;
}
