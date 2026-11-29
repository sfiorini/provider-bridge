import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, expect, test, vi } from "vitest";
import { configGraphFixture } from "../../test/configGraphFixtures";
import * as api from "../../rpc/configGraph";
import { OrderedRoutes } from "./OrderedRoutes";

afterEach(() => vi.restoreAllMocks());
async function select(label: string, value: string) {
  const el = document.querySelector(`md-outlined-select[label="${label}"]`)!;
  await (el as HTMLElement & { updateComplete: Promise<unknown> }).updateComplete;
  act(() => { Object.defineProperty(el, "value", { configurable: true, writable: true, value }); el.dispatchEvent(new Event("change")); });
}
function button(label: string) { return Array.from(document.querySelectorAll("md-outlined-button")).find(e => (e.getAttribute("aria-label") ?? e.textContent)?.trim() === label)!; }
function fixture() {
  const base = configGraphFixture(); const provider = base.resources.find(r => r.kind === "provider")!; const offer = base.resources.find(r => r.kind === "provider_offer")!; const route = base.resources.find(r => r.kind === "route")!;
  return configGraphFixture({ resources: [...base.resources, { ...provider, id: "other", value: { enabled: true } }, { ...offer, id: "other/slow", value: { enabled: true } }, { ...route, id: "wrapper", value: { members: [{ provider: "anthropic", model: "claude-sonnet" }] } }] });
}

test("stale candidate is rejected and disabled provider offers are unavailable", async () => {
  const graph = fixture(); const client = new QueryClient();
  const tree = (data: typeof graph) => <QueryClientProvider client={client}><OrderedRoutes graph={data} /></QueryClientProvider>;
  const { rerender } = render(tree(graph));
  await select("Available offer", "other/slow");
  const updated = { ...graph, revision: "rev-2", resources: graph.resources.map(r => r.kind === "provider" && r.id === "other" ? { ...r, value: { enabled: false } } : r) };
  rerender(tree(updated)); fireEvent.click(button("Add member"));
  expect(screen.getByText(/no longer available/)).toBeInTheDocument();
  expect(document.querySelector('md-select-option[value="other/slow"]')).not.toBeInTheDocument();
  expect(document.querySelector('md-outlined-select[label="Available offer"]')).toBeInTheDocument();
});

test("unrelated graph revision advances and conflicting wrapper draft can be retried", async () => {
  const graph = fixture(); const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const competing = { ...graph, revision: "rev-3", resources: graph.resources.map(r => r.kind === "route" && r.id === "wrapper" ? { ...r, value: { members: [{ provider: "other", model: "slow" }] } } : r) };
  vi.spyOn(api, "getConfigGraph").mockResolvedValue(competing);
  const patch = vi.spyOn(api, "patchConfigGraph").mockResolvedValueOnce({ result: "revisionConflict", revision: "rev-3" }).mockResolvedValueOnce({ result: "committed", revision: "rev-4" });
  const tree = (data: typeof graph) => <QueryClientProvider client={client}><OrderedRoutes graph={data} /></QueryClientProvider>;
  const { rerender } = render(tree(graph)); await select("Wrapper", "wrapper");
  await select("Available offer", "other/slow"); fireEvent.click(button("Add member"));
  rerender(tree({ ...graph, revision: "rev-2" })); fireEvent.click(button("Save wrapper"));
  await waitFor(() => expect(patch).toHaveBeenCalledWith(expect.objectContaining({ baseRevision: "rev-2" })));
  expect(await screen.findByText(/revisionConflict/)).toBeInTheDocument();
  expect(screen.getByText("Current saved members")).toBeInTheDocument();
  expect(screen.getAllByText("other/slow").length).toBeGreaterThan(0); fireEvent.click(button("Use latest revision"));
  expect(screen.getByText(/other\/slow/)).toBeInTheDocument(); fireEvent.click(button("Save wrapper"));
  await waitFor(() => expect(patch).toHaveBeenLastCalledWith(expect.objectContaining({ baseRevision: "rev-3", changes: [expect.objectContaining({ value: [{ provider: "anthropic", model: "claude-sonnet" }, { provider: "other", model: "slow" }] })] })));
});

test("failed conflict refresh blocks overwrite until a successful fetch", async () => {
  const graph = fixture(); const client = new QueryClient();
  vi.spyOn(api, "patchConfigGraph").mockResolvedValue({ result: "revisionConflict", revision: "rev-2" });
  vi.spyOn(api, "getConfigGraph").mockRejectedValueOnce(new Error("offline")).mockResolvedValue({ ...graph, revision: "rev-2" });
  render(<QueryClientProvider client={client}><OrderedRoutes graph={graph} /></QueryClientProvider>);
  await select("Wrapper", "wrapper"); fireEvent.click(button("Save wrapper"));
  expect(await screen.findByText(/Could not refresh the graph/)).toBeInTheDocument();
  expect(button("Use latest revision")).toBeUndefined();
  fireEvent.click(button("Retry graph refresh"));
  await waitFor(() => expect(button("Use latest revision")).toBeDefined());
  expect(screen.getByText("Current saved members")).toBeInTheDocument();
});
