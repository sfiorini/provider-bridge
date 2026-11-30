import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { getConfigGraph } from "../../rpc/configGraph";
import { queryKeys } from "../../rpc/queryKeys";
import { MaterialOutlinedButton } from "../../components/MaterialButton";
import { MaterialOutlinedTextField } from "../../components/MaterialTextField";
import { MaterialSelect } from "../../components/MaterialSelect";
import type { ConfigGraph } from "../../rpc/types";
import { useCreateConfigResource, usePatchConfigGraph } from "../configGraph/useConfigGraph";

type Member = { provider: string; model: string };

export function OrderedRoutes({ graph }: { graph: ConfigGraph }) {
  const routes = graph.resources.filter(r => r.kind === "route" && Array.isArray(r.value.members));
  const offers = graph.resources.filter(r => r.kind === "provider_offer");
  const available = (id: string) => {
    const offer = offers.find(o => o.id === id);
    const slash = id.indexOf("/");
    const provider = graph.resources.find(r => r.kind === "provider" && r.id === id.slice(0, slash));
    const allowed = provider?.value.allowed_offers;
    return !!offer && !!provider && provider.value.enabled !== false && offer.value.enabled !== false && (provider.value.managed !== true || (Array.isArray(allowed) && allowed.includes(id.slice(slash + 1))));
  };
  const [route, setRoute] = useState("");
  const [alias, setAlias] = useState("");
  const [members, setMembers] = useState<Member[]>([]);
  const [revision, setRevision] = useState(graph.revision);
  const [candidate, setCandidate] = useState("");
  const [message, setMessage] = useState("");
  const [needsReview, setNeedsReview] = useState(false);
  const [latest, setLatest] = useState<ConfigGraph | null>(null);
  const baseline = useRef("");
  const queryClient = useQueryClient();
  useEffect(() => {
    if (needsReview || graph.revision === revision) return;
    const current = routes.find(r => r.id === route);
    const currentMembers = current ? JSON.stringify(current.value.members) : "";
    if (!route || currentMembers === baseline.current) setRevision(graph.revision);
    else { setLatest(graph); setNeedsReview(true); setMessage("This wrapper changed elsewhere. Review your draft and the current members before saving."); }
  }, [graph.revision, revision, route]);
  const create = useCreateConfigResource();
  const patch = usePatchConfigGraph();
  const selectRoute = (id: string) => {
    setRoute(id); setAlias(id); setRevision(graph.revision); setMessage(""); setNeedsReview(false); setLatest(null); setCandidate("");
    const found = routes.find(r => r.id === id);
    baseline.current = found ? JSON.stringify(found.value.members) : "";
    setMembers(found ? (found.value.members as Member[]).map(m => ({ ...m })) : []);
  };
  const move = (index: number, delta: number) => setMembers(current => {
    const next = [...current]; const target = index + delta;
    if (target < 0 || target >= next.length) return current;
    [next[index], next[target]] = [next[target], next[index]]; return next;
  });
  const refreshLatest = async () => {
    setLatest(null);
    try { const before = queryClient.getQueryData<ConfigGraph>(queryKeys.configGraph); const fresh = await getConfigGraph(); const current = queryClient.getQueryData<ConfigGraph>(queryKeys.configGraph); const newest = current && current !== before ? current : fresh; queryClient.setQueryData(queryKeys.configGraph, newest); setLatest(newest); return true; }
    catch { setMessage("Could not refresh the graph. Retry the refresh before reviewing or saving."); return false; }
  };
  const save = async () => {
    try {
      const result = route
        ? await patch.mutateAsync({ baseRevision: revision, changes: [{ kind: "route", id: route, field: "members", value: members }] })
        : await create.mutateAsync({ kind: "route", body: { baseRevision: revision, id: alias, value: { members } } });
      if (result.result !== "committed" && result.result !== "restartRequired") {
        if (result.result === "revisionConflict") { setNeedsReview(true); if (!await refreshLatest()) return; }
        setMessage(`${result.result}: ${result.errors?.map(e => e.message).join(", ") || "Review your draft against the latest graph before retrying."}`); return;
      }
      baseline.current = JSON.stringify(members); setRevision(result.revision); setRoute(alias); setNeedsReview(false); setMessage("Wrapper saved.");
    } catch (error) { setNeedsReview(true); if (await refreshLatest()) setMessage(`${error instanceof Error ? error.message : "Save failed."} The outcome may have committed. Review the current members before retrying.`); }
  };
  return <section className="resource-section" aria-label="Ordered wrappers">
    <h2>Ordered wrappers</h2>
    <p>Members are tried in order. Disabled members remain in the list but are unavailable.</p>
    <MaterialSelect label="Wrapper" value={route} onChange={selectRoute} options={[{ value: "", label: "New wrapper" }, ...routes.map(r => ({ value: r.id, label: r.id }))]} />
    {!route && <MaterialOutlinedTextField label="Wrapper alias" value={alias} onInput={setAlias} />}
    <ol>{members.map((member, index) => {
      const id = `${member.provider}/${member.model}`;
      const offer = offers.find(o => o.id === id);
      return <li key={id}>{id}{!offer ? " (missing)" : offer.value.enabled === false ? " (disabled)" : !available(id) ? " (unavailable)" : ""}{" "}
        <MaterialOutlinedButton ariaLabel={`Move ${id} up`} disabled={index === 0} onClick={() => move(index, -1)}>Up</MaterialOutlinedButton>{" "}
        <MaterialOutlinedButton ariaLabel={`Move ${id} down`} disabled={index === members.length - 1} onClick={() => move(index, 1)}>Down</MaterialOutlinedButton>{" "}
        <MaterialOutlinedButton ariaLabel={`Remove ${id}`} onClick={() => setMembers(members.filter((_, i) => i !== index))}>Remove</MaterialOutlinedButton>
      </li>;
    })}</ol>
    <MaterialSelect label="Available offer" value={candidate} onChange={setCandidate} options={[{ value: "", label: "Choose an offer" }, ...offers.filter(o => available(o.id) && !members.some(m => `${m.provider}/${m.model}` === o.id)).map(o => ({ value: o.id, label: o.id }))]} />{" "}
    <MaterialOutlinedButton disabled={!candidate} onClick={() => { const slash = candidate.indexOf("/"); if (slash > 0 && available(candidate) && !members.some(m => `${m.provider}/${m.model}` === candidate)) setMembers([...members, { provider: candidate.slice(0, slash), model: candidate.slice(slash + 1) }]); else setMessage("That offer is no longer available or is already selected."); setCandidate(""); }}>Add member</MaterialOutlinedButton>{" "}
    {needsReview && <div>
      {latest ? <><h3>Current saved members</h3>{(() => { const current = latest.resources.find(r => r.kind === "route" && r.id === (route || alias)); const list = current?.value.members; return Array.isArray(list) ? <ol>{(list as Member[]).map((m, i) => <li key={`${m.provider}/${m.model}/${i}`}>{m.provider}/{m.model}</li>)}</ol> : <p>{current ? "The current route is not an ordered wrapper." : "No saved wrapper exists with this alias."}</p>; })()}
        <MaterialOutlinedButton onClick={() => { baseline.current = JSON.stringify(latest.resources.find(r => r.kind === "route" && r.id === route)?.value.members ?? ""); setRevision(latest.revision); setNeedsReview(false); setMessage("Draft retained. Review it before saving over the latest wrapper."); }}>Use latest revision</MaterialOutlinedButton></> : <MaterialOutlinedButton onClick={refreshLatest}>Retry graph refresh</MaterialOutlinedButton>}
    </div>}
    <MaterialOutlinedButton disabled={needsReview || !alias.trim() || !members.length || create.isPending || patch.isPending} onClick={save}>Save wrapper</MaterialOutlinedButton>
    {message && <p role="status">{message}</p>}
  </section>;
}
