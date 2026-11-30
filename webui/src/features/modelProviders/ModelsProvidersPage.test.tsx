import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, test, vi } from "vitest";
import { MemoryRouter } from "react-router-dom";
import { AppShell } from "../../app/App";
import { renderWithConsoleProviders } from "../../test/renderWithConsoleProviders";
import { expectPanelElementToBeFlat, expectPanelRuleToAvoidEdges } from "../../test/panelStyleAssertions";
import * as configGraph from "../../rpc/configGraph";
import { configGraphFixture } from "../../test/configGraphFixtures";
import { ModelsProvidersPage } from "./ModelsProvidersPage";

describe("ModelsProvidersPage", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  test("lists providers as summary rows and keeps provider bindings inside the model editor", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());

    renderWithConsoleProviders(<ModelsProvidersPage />);

    // Providers render as compact top-level summary rows, with no provider-offers disclosure on the row.
    const providerPanel = await screen.findByLabelText("Provider anthropic");
    expect(providerPanel.querySelector(".provider-offers__toggle")).not.toBeInTheDocument();
    expect(within(providerPanel).queryByRole("heading", { name: /Provider Offers/ })).not.toBeInTheDocument();
    expect(within(providerPanel).queryByText("anthropic/claude-sonnet")).not.toBeInTheDocument();

    // A model's provider bindings live behind the model editor dialog.
    const dialog = await openModelEditor();
    const supplyPanel = within(dialog).getByRole("region", { name: "Providers (1)" });

    expect(supplyPanel).toHaveClass("resource-field-group");
    expect(supplyPanel).toHaveClass("resource-field-group--advanced");
    expect(within(supplyPanel).getByRole("heading", { name: "Providers (1)" })).toBeInTheDocument();
    // Bindings are always expanded inside the dialog (no collapse toggle).
    expect(within(supplyPanel).queryByLabelText("Toggle Providers")).not.toBeInTheDocument();
    expect(within(supplyPanel).getByText("anthropic/claude-sonnet")).toBeInTheDocument();
    expect(supplyPanel.querySelector(".resource-field-group__header")).toContainElement(
      getMaterialButton(supplyPanel, "Add Provider", "filled")
    );
  });

  test("places Providers above Models and omits enabled toggles", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    vi.spyOn(configGraph, "patchConfigGraph").mockResolvedValue({
      result: "committed",
      revision: "rev-2"
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    const providers = await screen.findByRole("heading", { level: 2, name: "Providers (1)" });
    const models = screen.getByRole("heading", { name: "Models (1)" });

    expect(providers.compareDocumentPosition(models) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.queryByLabelText(/^enabled$/i)).not.toBeInTheDocument();
  });

  test("renders resource sections without outer tonal panels and keeps page header title-only", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());

    const { container } = renderWithConsoleProviders(
      <MemoryRouter>
        <AppShell content={<ModelsProvidersPage />} />
      </MemoryRouter>
    );

    expect(await screen.findByRole("heading", { level: 1, name: "Models & Providers" })).toBeInTheDocument();
    const pageHeader = container.querySelector(".page-header");
    expect(pageHeader).toBeInTheDocument();
    expect(within(pageHeader as HTMLElement).queryByText("Upstream")).not.toBeInTheDocument();
    expect(within(pageHeader as HTMLElement).queryByText("Manage provider endpoints and model definitions in one realtime editor."))
      .not.toBeInTheDocument();

    const providerSection = screen.getByRole("heading", { level: 2, name: "Providers (1)" }).closest("section");
    const modelSection = screen.getByRole("heading", { level: 2, name: "Models (1)" }).closest("section");
    expect(providerSection).toHaveClass("resource-section");
    expect(modelSection).toHaveClass("resource-section");
    expect(providerSection).not.toHaveClass("content-panel");
    expect(modelSection).not.toHaveClass("content-panel");
    expect(getComputedStyle(providerSection!).backgroundColor).toBe("rgba(0, 0, 0, 0)");
    expect(getComputedStyle(modelSection!).backgroundColor).toBe("rgba(0, 0, 0, 0)");
    expect(providerSection?.querySelector(".resource-editor-card")).toBeInTheDocument();
  });

  test("renders provider advanced feature structured controls without JSON editors or summary toggles", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    vi.spyOn(configGraph, "patchConfigGraph").mockResolvedValue({
      result: "committed",
      revision: "rev-2"
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    await screen.findByLabelText("Provider anthropic");
    // The full provider field surface (including advanced features) lives in the editor dialog.
    await openProviderEditor();
    const advancedFeatures = screen.getByRole("group", { name: "Advanced Features" });

    expect(getMaterialSelect(advancedFeatures, "Provider web search mode")).toBeInTheDocument();
    expect(getMaterialTextField(advancedFeatures, "Provider web search max uses")).toHaveAttribute("spellcheck", "false");
    expect(getMaterialTextField(advancedFeatures, "Provider web search search max rounds")).toHaveAttribute("spellcheck", "false");
    expect(queryMaterialTextField(advancedFeatures, "Provider web search JSON")).not.toBeInTheDocument();
    expect(queryMaterialTextField(advancedFeatures, "Provider extensions JSON")).not.toBeInTheDocument();
    expect(queryMaterialOutlinedButton(advancedFeatures, /Provider web search.*1 key/)).not.toBeInTheDocument();
    expect(queryMaterialOutlinedButton(advancedFeatures, /Provider extensions.*0 keys/)).not.toBeInTheDocument();
    expect(queryMaterialTextField(advancedFeatures, "Provider web search JSON editor")).not.toBeInTheDocument();
    expect(queryMaterialTextField(advancedFeatures, "Provider extensions JSON editor")).not.toBeInTheDocument();
  });

  test("autosaves provider fields and provider binding priority through graph patches", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    const patch = vi.spyOn(configGraph, "patchConfigGraph").mockResolvedValue({
      result: "committed",
      revision: "rev-2"
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    await screen.findByRole("heading", { level: 3, name: "anthropic" });
    await openProviderEditor();
    vi.useFakeTimers();
    const baseUrlField = getMaterialTextField(document, "Upstream base URL");
    setMaterialTextFieldValue(baseUrlField, "https://api.anthropic.test");
    fireEvent.blur(baseUrlField);

    await advanceAutosave();

    expect(patch).toHaveBeenCalledWith({
      baseRevision: "rev-1",
      changes: [
        {
          kind: "provider",
          id: "anthropic",
          field: "base_url",
          value: "https://api.anthropic.test"
        }
      ]
    });

    vi.useRealTimers();
    await closeResourceEditor();
    const dialog = await openModelEditor();
    const offerPanel = within(dialog)
      .getByText("anthropic/claude-sonnet")
      .closest("section")!;
    vi.useFakeTimers();
    const priorityField = getMaterialTextField(offerPanel, "Provider priority");
    setMaterialTextFieldValue(priorityField, "5");
    fireEvent.blur(priorityField);

    await advanceAutosave();

    expect(patch).toHaveBeenLastCalledWith({
      baseRevision: "rev-1",
      changes: [
        {
          kind: "provider_offer",
          id: "anthropic/claude-sonnet",
          field: "priority",
          value: 5
        }
      ]
    });
  });

  test("creates a provider with default OpenAI Responses protocol", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    const create = vi.spyOn(configGraph, "createConfigResource").mockResolvedValue({
      result: "committed",
      revision: "rev-2",
      graph: configGraphFixture({ revision: "rev-2" })
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    await waitForMaterialButton(document, "Add Provider");
    await userEvent.click(getMaterialButton(document, "Add Provider", "filled"));
    const form = screen.getByRole("form", { name: "Create Provider" });
    const providerIdField = getMaterialTextField(form, "Provider ID");
    const baseUrlField = getMaterialTextField(form, "Base URL");
    const apiKeyField = getMaterialTextField(form, "API key");
    expect(apiKeyField.type).toBe("password");
    expect(getMaterialButton(form, "Create Provider", "filled")).toHaveProperty("type", "submit");
    expect(form.querySelectorAll("input")).toHaveLength(0);

    setMaterialTextFieldValue(providerIdField, "openai");
    setMaterialTextFieldValue(baseUrlField, "https://api.openai.com/v1");
    setMaterialTextFieldValue(apiKeyField, "sk-test");
    await submitMaterialForm(form, "Create Provider");

    await waitFor(() => expect(create).toHaveBeenCalledWith("provider", {
      baseRevision: "rev-1",
      id: "openai",
      value: {
        base_url: "https://api.openai.com/v1",
        api_key: "sk-test",
        protocol: "openai-response"
      }
    }));
  });

  test("keeps add resource button icon colors aligned with secondary-container labels", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());

    const { container } = renderWithConsoleProviders(
      <MemoryRouter>
        <AppShell content={<ModelsProvidersPage />} />
      </MemoryRouter>
    );

    await waitFor(() => expect(getMaterialButton(container, "Add Provider", "filled")).toBeInTheDocument());
    const addProviderButton = getMaterialButton(container, "Add Provider", "filled");
    expectMaterialFilledButtonContentColors(addProviderButton, "var(--mb-color-on-secondary-container)");
  });

  test("lets users choose provider protocol and read create field help", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    const create = vi.spyOn(configGraph, "createConfigResource").mockResolvedValue({
      result: "committed",
      revision: "rev-2",
      graph: configGraphFixture({ revision: "rev-2" })
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    await waitForMaterialButton(document, "Add Provider");
    await userEvent.click(getMaterialButton(document, "Add Provider", "filled"));
    const form = screen.getByRole("form", { name: "Create Provider" });
    setMaterialTextFieldValue(getMaterialTextField(form, "Provider ID"), "gemini");
    setMaterialTextFieldValue(getMaterialTextField(form, "Base URL"), "https://generativelanguage.googleapis.com");
    setMaterialTextFieldValue(getMaterialTextField(form, "API key"), "gemini-key");
    const protocolSelect = getMaterialSelect(form, "Protocol");
    expect(protocolSelect.querySelector("[slot='trailing-icon']")).not.toBeInTheDocument();
    const protocolHelp = getMaterialIconButton(form, "Help for Protocol");
    expect(protocolHelp).toHaveClass("mb-field__select-help");
    expect(protocolHelp.closest(".mb-field__select-actions")).toBeInTheDocument();
    expect(getComputedStyle(protocolHelp).position).not.toBe("absolute");
    expect(protocolSelect).not.toContainElement(protocolHelp);
    await userEvent.click(protocolHelp);
    expect(within(form).getByRole("tooltip")).toHaveTextContent(
      "Selects the upstream API format: Anthropic Messages, OpenAI Responses, Google GenAI, or OpenAI Chat."
    );
    expect(protocolSelect.open).toBe(false);
    expect(protocolSelect.querySelector("[slot='leading-icon'] title")).toHaveTextContent("OpenAI");
    setMaterialSelectValue(protocolSelect, "google-genai");
    await waitFor(() => expect(protocolSelect.querySelector("[slot='leading-icon'] title")).toHaveTextContent("Gemini"));
    expect(getMaterialSelectOptions(protocolSelect).find((option) => option.value === "google-genai")
      ?.querySelector("[slot='start'] title")).toHaveTextContent("Gemini");
    await submitMaterialForm(form, "Create Provider");

    await waitFor(() => expect(create).toHaveBeenCalledWith("provider", {
      baseRevision: "rev-1",
      id: "gemini",
      value: {
        base_url: "https://generativelanguage.googleapis.com",
        api_key: "gemini-key",
        protocol: "google-genai"
      }
    }));
  });

  test("uses wider create panel field tracks than dense resource editors", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    vi.spyOn(configGraph, "createConfigResource").mockResolvedValue({
      result: "committed",
      revision: "rev-2",
      graph: configGraphFixture({ revision: "rev-2" })
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    await waitForMaterialButton(document, "Add Provider");
    await userEvent.click(getMaterialButton(document, "Add Provider", "filled"));
    const form = screen.getByRole("form", { name: "Create Provider" });

    expect(getMaterialTextField(form, "Provider ID").closest(".form-field--create-track")).toBeInTheDocument();
    expect(getMaterialTextField(form, "Base URL").closest(".form-field--create-track")).toBeInTheDocument();
    expect(getMaterialSelect(form, "Protocol").closest(".form-field--create-track")).toBeInTheDocument();
  });

  test("keeps create background panels tonal without borders or glow", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());

    renderWithConsoleProviders(
      <MemoryRouter>
        <AppShell content={<ModelsProvidersPage />} />
      </MemoryRouter>
    );

    await waitForMaterialButton(document, "Add Provider");
    await userEvent.click(getMaterialButton(document, "Add Provider", "filled"));
    const form = screen.getByRole("form", { name: "Create Provider" });

    expectPanelElementToBeFlat(form);
    expectPanelRuleToAvoidEdges(".create-resource__panel");
  });

  test("renders create text fields with official Material labels and trailing help slots", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());

    renderWithConsoleProviders(<ModelsProvidersPage />);

    await waitForMaterialButton(document, "Add Provider");
    await userEvent.click(getMaterialButton(document, "Add Provider", "filled"));
    const providerForm = screen.getByRole("form", { name: "Create Provider" });
    const providerIdField = getMaterialTextField(providerForm, "Provider ID");
    expect(providerIdField.label).toBe("Provider ID");
    expect(providerIdField).not.toHaveAttribute("aria-labelledby");
    expect(providerIdField).toHaveAttribute("spellcheck", "false");
    expect(providerIdField.closest(".form-field--create-track")?.querySelector(".schema-field__label")).not.toBeInTheDocument();
    expect(getMaterialTrailingIconButton(providerIdField, "Help for Provider ID")).toBeInTheDocument();

    await userEvent.click(getMaterialButton(providerForm, "Cancel", "outlined"));
    await waitForMaterialButton(document, "Add Model");
    await userEvent.click(getMaterialButton(document, "Add Model", "filled"));
    const modelForm = screen.getByRole("form", { name: "Create Model" });
    const displayNameField = getMaterialTextField(modelForm, "Display name");
    setMaterialTextFieldValue(displayNameField, "GPT-4o");
    expectLobeLeadingIcon(displayNameField);
    const contextWindowField = getMaterialTextField(modelForm, "Context window");
    const contextWindowRow = contextWindowField.closest(".create-resource__context-window-row");
    expect(contextWindowField.label).toBe("Context window");
    expect(contextWindowField).toHaveAttribute("spellcheck", "false");
    expect(contextWindowField.closest(".form-field--create-track")?.querySelector(".schema-field__label")).not.toBeInTheDocument();
    expect(getMaterialTrailingIconButton(contextWindowField, "Help for Context window")).toBeInTheDocument();
    expect(contextWindowRow).toHaveClass("form-field--create-track");
    expect(contextWindowRow).toHaveClass("form-grid__wide");
    expect(Array.from(contextWindowRow!.children).map((child) => child.className)).toEqual([
      "mb-field__control",
      "material-chip-group create-resource__context-window-presets"
    ]);
    expect(contextWindowRow!.children[0]).toContainElement(contextWindowField);
    expect(contextWindowRow!.children[1]).toContainElement(getMaterialFilterChip(modelForm, "128k"));
  });

  test("keeps create subpanel controls aligned with resource editor field styling", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());

    renderWithConsoleProviders(<ModelsProvidersPage />);

    await waitForMaterialButton(document, "Add Provider");
    await userEvent.click(getMaterialButton(document, "Add Provider", "filled"));
    const providerForm = screen.getByRole("form", { name: "Create Provider" });
    const baseUrlField = getMaterialTextField(providerForm, "Base URL");
    const apiKeyField = getMaterialTextField(providerForm, "API key");
    const protocolSelect = getMaterialSelect(providerForm, "Protocol");

    expect(getMaterialLeadingIcon(baseUrlField, "link")).toBeInTheDocument();
    expect(getMaterialLeadingIcon(apiKeyField, "key")).toBeInTheDocument();
    expect(protocolSelect.closest(".form-field--create-track")).toBeInTheDocument();
    expect(protocolSelect.querySelector("[slot='leading-icon'] svg")).toBeInTheDocument();

    await userEvent.click(getMaterialButton(providerForm, "Cancel", "outlined"));
    const supplyPanel = await openModelProviderBindings();
    await userEvent.click(getMaterialButton(supplyPanel, "Add Provider", "filled"));
    const offerForm = within(supplyPanel).getByRole("form", { name: "Create Provider" });
    expect(offerForm.querySelector(".material-static-chip")).not.toBeInTheDocument();
    expect(getMaterialAssistChip(offerForm, "claude-sonnet").closest(".schema-field")).toBeInTheDocument();
    expect(getMaterialSelect(offerForm, "Provider").value).toBe("anthropic");
  });

  test("creates a model with a 128k default context window", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    const create = vi.spyOn(configGraph, "createConfigResource").mockResolvedValue({
      result: "committed",
      revision: "rev-2",
      graph: configGraphFixture({ revision: "rev-2" })
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    await waitForMaterialButton(document, "Add Model");
    await userEvent.click(getMaterialButton(document, "Add Model", "filled"));
    const form = screen.getByRole("form", { name: "Create Model" });
    setMaterialTextFieldValue(getMaterialTextField(form, "Model ID"), "gpt-4o");
    setMaterialTextFieldValue(getMaterialTextField(form, "Display name"), "GPT-4o");
    await submitMaterialForm(form, "Create Model");

    await waitFor(() => expect(create).toHaveBeenCalledWith("model", {
      baseRevision: "rev-1",
      id: "gpt-4o",
      value: {
        display_name: "GPT-4o",
        context_window: 128000
      }
    }));
  });

  test("lets users edit model context window through presets or custom input", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    const create = vi.spyOn(configGraph, "createConfigResource").mockResolvedValue({
      result: "committed",
      revision: "rev-2",
      graph: configGraphFixture({ revision: "rev-2" })
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    await waitForMaterialButton(document, "Add Model");
    await userEvent.click(getMaterialButton(document, "Add Model", "filled"));
    const form = screen.getByRole("form", { name: "Create Model" });
    await userEvent.click(getMaterialIconButton(form, "Help for Context window"));
    expect(within(form).getByRole("tooltip")).toHaveTextContent("Maximum tokens the model can handle");
    const presetChip = getMaterialFilterChip(form, "400k");
    await userEvent.click(presetChip);
    expect(getMaterialTextField(form, "Context window").value).toBe("400000");

    setMaterialTextFieldValue(getMaterialTextField(form, "Context window"), "640000");
    setMaterialTextFieldValue(getMaterialTextField(form, "Model ID"), "gpt-large");
    setMaterialTextFieldValue(getMaterialTextField(form, "Display name"), "GPT Large");
    await submitMaterialForm(form, "Create Model");

    await waitFor(() => expect(create).toHaveBeenCalledWith("model", {
      baseRevision: "rev-1",
      id: "gpt-large",
      value: {
        display_name: "GPT Large",
        context_window: 640000
      }
    }));
  });

  test("rejects non-positive custom model context windows", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    const create = vi.spyOn(configGraph, "createConfigResource").mockResolvedValue({
      result: "committed",
      revision: "rev-2",
      graph: configGraphFixture({ revision: "rev-2" })
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    await waitForMaterialButton(document, "Add Model");
    await userEvent.click(getMaterialButton(document, "Add Model", "filled"));
    const form = screen.getByRole("form", { name: "Create Model" });
    setMaterialTextFieldValue(getMaterialTextField(form, "Context window"), "0");
    setMaterialTextFieldValue(getMaterialTextField(form, "Model ID"), "zero-window");
    await submitMaterialForm(form, "Create Model");

    expect(await within(form).findByRole("alert")).toHaveTextContent(
      "Context window must be greater than zero."
    );
    expect(create).not.toHaveBeenCalled();
    expect(getMaterialTextField(form, "Context window").value).toBe("0");
  });

  test("creates provider binding from the selected model without billing by default", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    const create = vi.spyOn(configGraph, "createConfigResource").mockResolvedValue({
      result: "committed",
      revision: "rev-2",
      graph: configGraphFixture({ revision: "rev-2" })
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    const supplyPanel = await openModelProviderBindings();
    await userEvent.click(getMaterialButton(supplyPanel, "Add Provider", "filled"));
    const form = within(supplyPanel).getByRole("form", { name: "Create Provider" });
    expect(getMaterialAssistChip(form, "claude-sonnet")).toBeInTheDocument();
    expect(getMaterialSelect(form, "Provider").value).toBe("anthropic");
    expect(queryMaterialTextField(form, "Input price")).not.toBeInTheDocument();
    expect(getMaterialSwitch(form, "Billing").selected).toBe(false);
    setMaterialTextFieldValue(getMaterialTextField(form, "Upstream name"), "claude-3-5-sonnet-latest");
    await submitMaterialForm(form, "Create Provider");

    await waitFor(() => expect(create).toHaveBeenCalledWith("provider_offer", {
      baseRevision: "rev-1",
      id: "anthropic/claude-sonnet",
      value: {
        model: "claude-sonnet",
        upstream_name: "claude-3-5-sonnet-latest",
        priority: 1
      }
    }));
  });

  test("creates provider billing only when the optional billing switch is enabled", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    const create = vi.spyOn(configGraph, "createConfigResource").mockResolvedValue({
      result: "committed",
      revision: "rev-2",
      graph: configGraphFixture({ revision: "rev-2" })
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    const supplyPanel = await openModelProviderBindings();
    await userEvent.click(getMaterialButton(supplyPanel, "Add Provider", "filled"));
    const form = within(supplyPanel).getByRole("form", { name: "Create Provider" });
    setMaterialSwitchSelected(getMaterialSwitch(form, "Billing"), true);
    expect(getMaterialTextField(form, "Input price")).toHaveAttribute("spellcheck", "false");
    expect(getMaterialTextField(form, "Output price")).toHaveAttribute("spellcheck", "false");
    expect(getMaterialTextField(form, "Cache write price")).toHaveAttribute("spellcheck", "false");
    expect(getMaterialTextField(form, "Cache read price")).toHaveAttribute("spellcheck", "false");
    setMaterialTextFieldValue(getMaterialTextField(form, "Upstream name"), "claude-3-5-sonnet-latest");
    setMaterialTextFieldValue(getMaterialTextField(form, "Input price"), "3");
    setMaterialTextFieldValue(getMaterialTextField(form, "Output price"), "15");
    setMaterialTextFieldValue(getMaterialTextField(form, "Cache write price"), "3.75");
    setMaterialTextFieldValue(getMaterialTextField(form, "Cache read price"), "0.3");
    await submitMaterialForm(form, "Create Provider");

    await waitFor(() => expect(create).toHaveBeenCalledWith("provider_offer", {
      baseRevision: "rev-1",
      id: "anthropic/claude-sonnet",
      value: {
        model: "claude-sonnet",
        upstream_name: "claude-3-5-sonnet-latest",
        priority: 1,
        pricing: {
          input_price: 3,
          output_price: 15,
          cache_write_price: 3.75,
          cache_read_price: 0.3
        }
      }
    }));
  });

  test("rejects invalid provider numbers without submitting the create request", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    const create = vi.spyOn(configGraph, "createConfigResource").mockResolvedValue({
      result: "committed",
      revision: "rev-2",
      graph: configGraphFixture({ revision: "rev-2" })
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    const supplyPanel = await openModelProviderBindings();
    await userEvent.click(getMaterialButton(supplyPanel, "Add Provider", "filled"));
    const form = within(supplyPanel).getByRole("form", { name: "Create Provider" });
    setMaterialTextFieldValue(getMaterialTextField(form, "Priority"), "fast");
    setMaterialTextFieldValue(getMaterialTextField(form, "Upstream name"), "claude-3-5-sonnet-latest");
    await submitMaterialForm(form, "Create Provider");

    expect(screen.getByRole("alert")).toHaveTextContent("Priority must be a valid number.");
    expect(getMaterialTextField(form, "Priority").value).toBe("fast");
    expect(create).not.toHaveBeenCalled();
  });

  test("keeps create dialog input values when backend rejects duplicate ids", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    vi.spyOn(configGraph, "createConfigResource").mockRejectedValue(
      Object.assign(new Error("Request failed"), {
        raw: {
          errors: [
            {
              message: 'provider "anthropic" already exists'
            }
          ]
        }
      })
    );

    renderWithConsoleProviders(<ModelsProvidersPage />);

    await waitForMaterialButton(document, "Add Provider");
    await userEvent.click(getMaterialButton(document, "Add Provider", "filled"));
    const form = screen.getByRole("form", { name: "Create Provider" });
    setMaterialTextFieldValue(getMaterialTextField(form, "Provider ID"), "anthropic");
    setMaterialTextFieldValue(getMaterialTextField(form, "Base URL"), "https://api.anthropic.com");
    setMaterialTextFieldValue(getMaterialTextField(form, "API key"), "sk-ant");
    await submitMaterialForm(form, "Create Provider");

    expect(await screen.findByRole("alert")).toHaveTextContent('provider "anthropic" already exists');
    expect(getMaterialTextField(form, "Provider ID").value).toBe("anthropic");
    expect(getMaterialTextField(form, "Base URL").value).toBe("https://api.anthropic.com");
  });

  test("deletes provider resources only after inline confirmation", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    const graphAfterDelete = configGraphFixture({
      revision: "rev-2",
      resources: configGraphFixture().resources.filter((resource) => resource.id !== "anthropic")
    });
    const remove = vi.spyOn(configGraph, "deleteConfigResource").mockResolvedValue({
      result: "committed",
      revision: "rev-2",
      graph: graphAfterDelete
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    const providerPanel = await screen.findByLabelText("Provider anthropic");
    await userEvent.click(getMaterialButton(providerPanel, "Delete Provider anthropic", "filled"));

    expect(remove).not.toHaveBeenCalled();
    await userEvent.click(getMaterialButton(providerPanel, "Confirm delete anthropic", "filled"));

    expect(remove).toHaveBeenCalledWith("provider", "anthropic", "rev-1");
    expect(screen.queryByLabelText("Provider anthropic")).not.toBeInTheDocument();
  });

  test("deletes provider bindings and keeps slash identifiers intact", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    const graphAfterDelete = configGraphFixture({
      revision: "rev-2",
      resources: configGraphFixture().resources.filter((resource) => resource.id !== "anthropic/claude-sonnet")
    });
    const remove = vi.spyOn(configGraph, "deleteConfigResource").mockResolvedValue({
      result: "committed",
      revision: "rev-2",
      graph: graphAfterDelete
    });

    renderWithConsoleProviders(<ModelsProvidersPage />);

    const dialog = await openModelEditor();
    const offerPanel = within(dialog)
      .getByText("anthropic/claude-sonnet")
      .closest("section")!;
    await userEvent.click(getMaterialButton(offerPanel, "Delete Provider anthropic/claude-sonnet", "filled"));
    await userEvent.click(getMaterialButton(offerPanel, "Confirm delete anthropic/claude-sonnet", "filled"));

    expect(remove).toHaveBeenCalledWith("provider_offer", "anthropic/claude-sonnet", "rev-1");
    expect(screen.queryByText("anthropic/claude-sonnet")).not.toBeInTheDocument();
  });

  test("surfaces delete errors without removing the model card", async () => {
    vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
    vi.spyOn(configGraph, "deleteConfigResource").mockRejectedValue(
      Object.assign(new Error("Request failed"), {
        raw: {
          errors: [
            {
              message: 'model "claude-sonnet" is still referenced'
            }
          ]
        }
      })
    );

    renderWithConsoleProviders(<ModelsProvidersPage />);

    const modelPanel = (await screen.findByRole("heading", { level: 3, name: "claude-sonnet" }))
      .closest("section")!;
    await userEvent.click(getMaterialButton(modelPanel, "Delete Model claude-sonnet", "filled"));
    await userEvent.click(getMaterialButton(modelPanel, "Confirm delete claude-sonnet", "filled"));

    expect(await within(modelPanel).findByRole("alert")).toHaveTextContent(
      'model "claude-sonnet" is still referenced'
    );
    expect(within(modelPanel).getByRole("heading", { level: 3, name: "claude-sonnet" })).toBeInTheDocument();
  });
});

async function advanceAutosave() {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(450);
    await Promise.resolve();
  });
}

function getOutlinedButton(container: ParentNode, label: string): HTMLElement {
  const element = Array.from(container.querySelectorAll("md-outlined-button")).find(
    (candidate) => (candidate.getAttribute("aria-label") ?? candidate.textContent ?? "").includes(label)
  );
  if (!element) {
    throw new Error(`Expected a Material Web outlined button labelled "${label}".`);
  }
  return element as HTMLElement;
}

function resourceDialog(): HTMLElement {
  const dialog = document.querySelector("md-dialog.resource-editor-dialog");
  if (!dialog) {
    throw new Error("Expected the resource editor dialog to be open.");
  }
  return dialog as HTMLElement;
}

async function openProviderEditor(label = "Edit Provider anthropic") {
  const button = await waitFor(() => getOutlinedButton(document, label));
  await userEvent.click(button);
  await waitFor(() => expect(resourceDialog()).toBeInTheDocument());
  return resourceDialog();
}

async function openModelEditor(label = "Edit Model claude-sonnet") {
  const button = await waitFor(() => getOutlinedButton(document, label));
  await userEvent.click(button);
  await waitFor(() => expect(resourceDialog()).toBeInTheDocument());
  return resourceDialog();
}

async function openModelProviderBindings() {
  // Provider bindings are always expanded inside the model editor dialog now.
  const dialog = await openModelEditor();
  return within(dialog).getByRole("region", { name: "Providers (1)" });
}

async function closeResourceEditor() {
  const closeButton = resourceDialog().querySelector('md-icon-button[aria-label="Close"]');
  if (closeButton) {
    await userEvent.click(closeButton as HTMLElement);
  }
  await waitFor(() => expect(document.querySelector("md-dialog.resource-editor-dialog")).not.toBeInTheDocument());
}


type MaterialTextFieldElement = HTMLElement & {
  label: string;
  type: string;
  value: string;
};

type MaterialSelectElement = HTMLElement & {
  label: string;
  open: boolean;
  value: string;
};

type MaterialSelectOptionElement = HTMLElement & {
  displayText: string;
  value: string;
};

function getMaterialTextField(container: ParentNode, label: string) {
  const element = Array.from(container.querySelectorAll<MaterialTextFieldElement>("md-outlined-text-field")).find(
    (candidate) => materialElementLabel(candidate) === label
  );
  if (!element) {
    throw new Error(`Expected a Material Web outlined text field labelled "${label}".`);
  }
  return element;
}

function queryMaterialTextField(container: ParentNode, label: string) {
  return Array.from(container.querySelectorAll<MaterialTextFieldElement>("md-outlined-text-field")).find(
    (candidate) => materialElementLabel(candidate) === label
  ) ?? null;
}

function getMaterialSelect(container: ParentNode, label: string) {
  const element = Array.from(container.querySelectorAll<MaterialSelectElement>("md-outlined-select")).find(
    (candidate) => materialElementLabel(candidate) === label
  );
  if (!element) {
    throw new Error(`Expected a Material Web select labelled "${label}".`);
  }
  return element;
}

function getMaterialSelectOptions(select: ParentNode) {
  const options = Array.from(select.querySelectorAll<MaterialSelectOptionElement>("md-select-option"));
  if (options.length === 0) {
    throw new Error("Expected Material Web select options to be rendered.");
  }
  return options;
}

function getMaterialSwitch(container: ParentNode, label: string) {
  const element = Array.from(container.querySelectorAll("md-switch")).find(
    (candidate) => candidate.getAttribute("aria-label") === label
  );
  if (!element) {
    throw new Error(`Expected a Material Web switch labelled "${label}".`);
  }
  return element as HTMLElement & { selected: boolean };
}

function materialElementLabel(element: HTMLElement & { label?: string }) {
  const labelledBy = element.getAttribute("aria-labelledby");
  if (labelledBy) {
    return labelledBy
      .split(/\s+/)
      .map((id) => document.getElementById(id)?.textContent?.trim() ?? "")
      .filter(Boolean)
      .join(" ");
  }
  return element.label || element.getAttribute("aria-label") || element.getAttribute("label") || "";
}

function getMaterialButton(container: ParentNode, label: string, variant: "filled" | "outlined" = "outlined") {
  const tagName = variant === "filled" ? "md-filled-button" : "md-outlined-button";
  const element = Array.from(container.querySelectorAll(tagName)).find(
    (candidate) => {
      const accessibleLabel = candidate.getAttribute("aria-label") ?? candidate.textContent ?? "";
      return accessibleLabel.includes(label);
    }
  );
  if (!element) {
    throw new Error(`Expected a Material Web ${variant} button labelled "${label}".`);
  }
  return element as HTMLElement & { type: string };
}

function queryMaterialOutlinedButton(container: ParentNode, label: RegExp) {
  return Array.from(container.querySelectorAll("md-outlined-button")).find(
    (candidate) => label.test(candidate.getAttribute("aria-label") ?? candidate.textContent ?? "")
  ) ?? null;
}

function expectMaterialFilledButtonContentColors(button: HTMLElement, colorToken: string) {
  expect(button.tagName.toLowerCase()).toBe("md-filled-button");
  for (const property of [
    "--md-filled-button-label-text-color",
    "--md-filled-button-hover-label-text-color",
    "--md-filled-button-focus-label-text-color",
    "--md-filled-button-pressed-label-text-color",
    "--md-filled-button-icon-color",
    "--md-filled-button-hover-icon-color",
    "--md-filled-button-focus-icon-color",
    "--md-filled-button-pressed-icon-color"
  ]) {
    expect(getComputedStyle(button).getPropertyValue(property).trim()).toBe(colorToken);
  }
}

async function waitForMaterialButton(container: ParentNode, label: string, variant: "filled" | "outlined" = "filled") {
  await waitFor(() => expect(getMaterialButton(container, label, variant)).toBeInTheDocument());
}

function getMaterialIconButton(container: ParentNode, label: string) {
  const element = Array.from(container.querySelectorAll("md-icon-button")).find(
    (candidate) => candidate.getAttribute("aria-label") === label
  );
  if (!element) {
    throw new Error(`Expected a Material Web icon button labelled "${label}".`);
  }
  return element as HTMLElement;
}

function getMaterialTrailingIconButton(container: ParentNode, label: string) {
  const element = Array.from(container.querySelectorAll("md-icon-button")).find(
    (candidate) => candidate.getAttribute("slot") === "trailing-icon" && candidate.getAttribute("aria-label") === label
  );
  if (!element) {
    throw new Error(`Expected a Material Web trailing icon button labelled "${label}".`);
  }
  return element as HTMLElement;
}

function getMaterialLeadingIcon(container: ParentNode, icon: string) {
  const element = Array.from(container.querySelectorAll("md-icon")).find(
    (candidate) => candidate.getAttribute("slot") === "leading-icon" && candidate.textContent?.trim() === icon
  );
  if (!element) {
    throw new Error(`Expected a Material Web leading icon "${icon}".`);
  }
  return element as HTMLElement;
}

function expectLobeLeadingIcon(fieldElement: HTMLElement) {
  const leadingIcon = fieldElement.querySelector("[slot='leading-icon']");
  expect(leadingIcon).toBeInTheDocument();
  expect(leadingIcon?.querySelector("svg")).toBeInTheDocument();
}

function getMaterialFilterChip(container: ParentNode, label: string) {
  const element = Array.from(container.querySelectorAll("md-filter-chip")).find(
    (candidate) => candidate.textContent?.trim() === label
  );
  if (!element) {
    throw new Error(`Expected a Material Web filter chip labelled "${label}".`);
  }
  return element as HTMLElement & { selected: boolean };
}

function getMaterialAssistChip(container: ParentNode, label: string) {
  const element = Array.from(container.querySelectorAll("md-assist-chip")).find(
    (candidate) => candidate.textContent?.trim() === label
  );
  if (!element) {
    throw new Error(`Expected a Material Web assist chip labelled "${label}".`);
  }
  return element as HTMLElement;
}

function getMaterialChipSet(container: ParentNode, label: string) {
  const element = Array.from(container.querySelectorAll("md-chip-set")).find(
    (candidate) => candidate.getAttribute("aria-label") === label
  );
  if (!element) {
    throw new Error(`Expected a Material Web chip set labelled "${label}".`);
  }
  return element as HTMLElement;
}

function setMaterialTextFieldValue(element: MaterialTextFieldElement, value: string) {
  act(() => {
    element.value = value;
    element.dispatchEvent(new InputEvent("input", { bubbles: true, composed: true }));
  });
}

function setMaterialSelectValue(element: MaterialSelectElement, value: string) {
  act(() => {
    let selectedValue = value;
    Object.defineProperty(element, "value", {
      configurable: true,
      get: () => selectedValue,
      set: (next: string) => {
        selectedValue = next;
      }
    });
    element.dispatchEvent(new Event("change", { bubbles: true, composed: true }));
  });
}

function setMaterialSwitchSelected(element: HTMLElement & { selected: boolean }, selected: boolean) {
  act(() => {
    element.selected = selected;
    element.dispatchEvent(new Event("change", { bubbles: true, composed: true }));
  });
}

async function submitMaterialForm(container: ParentNode, submitLabel: string) {
  const button = getMaterialButton(container, submitLabel, "filled");
  const form = button.closest("form");
  if (!form) {
    throw new Error("Expected Material Web submit button inside a form.");
  }
  let clicked = false;
  let submitted = false;
  button.addEventListener("click", () => {
    clicked = true;
  }, { once: true });
  form.addEventListener("submit", () => {
    submitted = true;
  }, { once: true });
  await userEvent.click(button);
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(clicked).toBe(true);
  if (!submitted) {
    await act(async () => {
      form.requestSubmit();
      await Promise.resolve();
    });
  }
}

test("ACP enrollment uses a write-only key and reports invalid credentials", async () => {
  vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(configGraphFixture());
  const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ error: { code: "credential_rejected", message: "Invalid key" } }), { status: 400, headers: { "Content-Type": "application/json" } }));
  renderWithConsoleProviders(<ModelsProvidersPage />);
  await screen.findByText("ACP management");
  const region = screen.getByRole("region", { name: "ACP management" });
  expect(region.querySelector('md-outlined-text-field[label="API key"]')).toHaveAttribute("spellcheck", "false");
  expect(screen.getByText(/cannot carry tools/)).toBeInTheDocument();
  setMaterialTextFieldValue(getMaterialTextField(region, "Provider ID"), "agent");
  setMaterialTextFieldValue(getMaterialTextField(region, "API key"), "bad-key");
  fireEvent.click(getMaterialButton(region, "Enroll and test key"));
  expect(await screen.findByText("Invalid key")).toBeInTheDocument();
  expect(fetchMock).toHaveBeenCalledWith("/api/v1/acp/providers/agent/enroll", expect.objectContaining({ method: "POST", body: expect.stringContaining('"secret":"bad-key"') }));
  expect(getMaterialTextField(region, "API key").value).toBe("");
});

test("ACP discovery refresh retains enabled offers and flags disappeared selections", async () => {
  const base = configGraphFixture();
  const provider = base.resources.find(r => r.kind === "provider")!;
  const offer = base.resources.find(r => r.kind === "provider_offer")!;
  const graph = configGraphFixture({ resources: [...base.resources, { ...provider, id: "agent", value: { protocol: "acp", acp: { runner_id: "runner", profile_id: "opencode", credential_instance: "agent", credential_version: "1" } } }, { ...offer, id: "agent/model", value: { model: "model", upstream_name: "model", enabled: true } }] });
  vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(graph);
  const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ probe: { modelOptions: [{ value: "new/model" }], prompt: { outcome: "success" } }, disappeared: ["model"] }), { status: 200, headers: { "Content-Type": "application/json" } }));
  renderWithConsoleProviders(<ModelsProvidersPage />);
  await screen.findByText("ACP management");
  const region = screen.getByRole("region", { name: "ACP management" });
  const select = getMaterialSelect(region, "ACP provider");
  act(() => { Object.defineProperty(select, "value", { configurable: true, writable: true, value: "agent" }); select.dispatchEvent(new Event("change")); });
  setMaterialTextFieldValue(getMaterialTextField(region, "Exact model option"), "pending/manual");
  fireEvent.click(getMaterialButton(region, "Test and discover"));
  expect(await screen.findByText(/Previously enabled offers no longer discovered: model/)).toBeInTheDocument();
  expect(getMaterialTextField(region, "Exact model option").value).toBe("pending/manual");
  expect(screen.getByText(/agent\/model — enabled/)).toBeInTheDocument();
  expect(fetchMock).toHaveBeenCalledWith("/api/v1/acp/providers/agent/probe", expect.objectContaining({ body: expect.stringContaining('"prompt":') }));
});

test.each(["unbound", "revoked_pending_runner"])("ACP %s response refreshes the committed graph and reports pending state", async (status) => {
  const base = configGraphFixture();
  const p = base.resources.find(r => r.kind === "provider")!;
  const graph = configGraphFixture({ resources: [...base.resources, { ...p, id: "agent", value: { protocol: "acp", acp: { runner_id: "runner" } } }] });
  const load = vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(graph);
  vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ status, provider: "agent", revision: "2", error: "runner offline" }), { status: 502, headers: { "Content-Type": "application/json" } }));
  renderWithConsoleProviders(<ModelsProvidersPage />);
  await screen.findByText("ACP management");
  const region = screen.getByRole("region", { name: "ACP management" });
  const select = getMaterialSelect(region, "ACP provider");
  act(() => { Object.defineProperty(select, "value", { configurable: true, writable: true, value: "agent" }); select.dispatchEvent(new Event("change")); });
  if (status === "unbound") { setMaterialTextFieldValue(getMaterialTextField(region, "API key"), "key"); fireEvent.click(getMaterialButton(region, "Rotate key")); }
  else fireEvent.click(getMaterialButton(region, "Revoke key"));
  expect(await screen.findByText(new RegExp(`Server status: ${status}.*graph was changed`))).toBeInTheDocument();
  expect(load.mock.calls.length).toBeGreaterThanOrEqual(2);
});

test("ACP null discovery is scoped to selected provider and reports unsupported fields", async () => {
  const base = configGraphFixture(); const p = base.resources.find(r => r.kind === "provider")!; const o = base.resources.find(r => r.kind === "provider_offer")!;
  const graph = configGraphFixture({ resources: [...base.resources, { ...p, id: "agent", value: { protocol: "acp", acp: { runner_id: "shared", profile_id: "opencode", credential_instance: "agent", credential_version: 1 } } }, { ...o, id: "agent/one", value: { upstream_name: "selected/model", enabled: true } }] });
  vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(graph);
  const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(new Response(JSON.stringify({ probe: { modelOptions: null }, disappeared: ["other/provider"] }), { status: 200, headers: { "Content-Type": "application/json" } })).mockResolvedValueOnce(new Response(JSON.stringify({ error: { code: "unsupported", message: "Unsupported field: max_tokens" } }), { status: 400, headers: { "Content-Type": "application/json" } }));
  renderWithConsoleProviders(<ModelsProvidersPage />); await screen.findByText("ACP management");
  const region = screen.getByRole("region", { name: "ACP management" }); const select = getMaterialSelect(region, "ACP provider");
  act(() => { Object.defineProperty(select, "value", { configurable: true, writable: true, value: "agent" }); select.dispatchEvent(new Event("change")); });
  fireEvent.click(getMaterialButton(region, "Test and discover"));
  expect(await screen.findByText(/Model discovery is unavailable/)).toBeInTheDocument();
  expect(screen.queryByText(/no longer discovered/)).not.toBeInTheDocument();
  expect(screen.queryByText(/other\/provider/)).not.toBeInTheDocument();
  setMaterialTextFieldValue(getMaterialTextField(region, "Exact model option"), "selected/model");
  fireEvent.click(getMaterialButton(region, "Verify and enable offer"));
  expect(await screen.findByText("Unsupported field: max_tokens")).toBeInTheDocument();
  expect(fetchMock).toHaveBeenCalledTimes(2);
});

test("ACP revision conflict refreshes the graph and retains the key for retry", async () => {
  vi.spyOn(configGraph, "getConfigGraph").mockResolvedValueOnce(configGraphFixture()).mockResolvedValue(configGraphFixture({ revision: "rev-2" }));
  const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValueOnce(new Response(JSON.stringify({ error: { code: "revision_conflict", message: "Revision conflict" } }), { status: 409, headers: { "Content-Type": "application/json" } })).mockResolvedValueOnce(new Response(JSON.stringify({ status: "bound" }), { status: 200, headers: { "Content-Type": "application/json" } }));
  renderWithConsoleProviders(<ModelsProvidersPage />); await screen.findByText("ACP management");
  const region = screen.getByRole("region", { name: "ACP management" });
  setMaterialTextFieldValue(getMaterialTextField(region, "Provider ID"), "agent"); setMaterialTextFieldValue(getMaterialTextField(region, "API key"), "retry-key");
  fireEvent.click(getMaterialButton(region, "Enroll and test key"));
  expect(await screen.findByText(/Graph refreshed; review and retry/)).toBeInTheDocument();
  expect(getMaterialTextField(region, "API key").value).toBe("retry-key");
  fireEvent.click(getMaterialButton(region, "Enroll and test key"));
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
  expect(fetchMock.mock.calls[1][1]?.body).toEqual(expect.stringContaining('"base_revision":"rev-2"'));
});

test("unbound provider sharing a runner cannot probe another credential", async () => {
  const base = configGraphFixture(); const p = base.resources.find(r => r.kind === "provider")!;
  const graph = configGraphFixture({ resources: [...base.resources, { ...p, id: "unbound", value: { protocol: "acp", acp: { runner_id: "shared", profile_id: "opencode" } } }, { ...p, id: "bound", value: { protocol: "acp", acp: { runner_id: "shared", profile_id: "opencode", credential_instance: "bound", credential_version: 1 } } }] });
  vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(graph); const fetchMock = vi.spyOn(globalThis, "fetch");
  renderWithConsoleProviders(<ModelsProvidersPage />); await screen.findByText("ACP management");
  const region = screen.getByRole("region", { name: "ACP management" }); const select = getMaterialSelect(region, "ACP provider");
  act(() => { Object.defineProperty(select, "value", { configurable: true, writable: true, value: "unbound" }); select.dispatchEvent(new Event("change")); });
  expect((getMaterialButton(region, "Test and discover") as unknown as HTMLElement & { disabled: boolean }).disabled).toBe(true);
  fireEvent.click(getMaterialButton(region, "Test and discover")); expect(fetchMock).not.toHaveBeenCalled();
  vi.restoreAllMocks();
});

test("bound providers sharing a runner use the selected provider probe", async () => {
  const base = configGraphFixture(); const p = base.resources.find(r => r.kind === "provider")!;
  const graph = configGraphFixture({ resources: [...base.resources, ...["one", "two"].map(id => ({ ...p, id, value: { protocol: "acp", acp: { runner_id: "shared", profile_id: "opencode", credential_instance: id, credential_version: 1 } } }))] });
  vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(graph); const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ probe: { modelOptions: [], prompt: { outcome: "success" } } }), { status: 200, headers: { "Content-Type": "application/json" } }));
  renderWithConsoleProviders(<ModelsProvidersPage />); await screen.findByText("ACP management");
  const region = screen.getByRole("region", { name: "ACP management" }); const select = getMaterialSelect(region, "ACP provider");
  act(() => { Object.defineProperty(select, "value", { configurable: true, writable: true, value: "two" }); select.dispatchEvent(new Event("change")); });
  fireEvent.click(getMaterialButton(region, "Test and discover"));
  expect(await screen.findByText("Authentication test succeeded.")).toBeInTheDocument(); expect(fetchMock).toHaveBeenCalledWith("/api/v1/acp/providers/two/probe", expect.anything());
});

test("confirmed enrollment stays confirmed if graph refresh fails", async () => {
  vi.spyOn(configGraph, "getConfigGraph").mockResolvedValueOnce(configGraphFixture()).mockRejectedValue(new Error("offline"));
  vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ status: "bound" }), { status: 200, headers: { "Content-Type": "application/json" } }));
  renderWithConsoleProviders(<ModelsProvidersPage />); await screen.findByText("ACP management");
  const region = screen.getByRole("region", { name: "ACP management" });
  setMaterialTextFieldValue(getMaterialTextField(region, "Provider ID"), "agent"); setMaterialTextFieldValue(getMaterialTextField(region, "API key"), "key");
  fireEvent.click(getMaterialButton(region, "Enroll and test key"));
  expect(await screen.findByText(/Credential verified and saved.*Graph refresh failed/)).toBeInTheDocument();
  expect(getMaterialButton(region, "Refresh graph")).toBeInTheDocument();
});

test("unknown enrollment outcome selects a confirmed new provider and warns before retry", async () => {
  const base = configGraphFixture(); const p = base.resources.find(r => r.kind === "provider")!;
  const fresh = configGraphFixture({ revision: "rev-2", resources: [...base.resources, { ...p, id: "agent", value: { protocol: "acp", acp: { runner_id: "runner" } } }] });
  vi.spyOn(configGraph, "getConfigGraph").mockResolvedValueOnce(base).mockResolvedValue(fresh);
  vi.spyOn(globalThis, "fetch").mockRejectedValue(new TypeError("Connection lost"));
  renderWithConsoleProviders(<ModelsProvidersPage />); await screen.findByText("ACP management");
  const region = screen.getByRole("region", { name: "ACP management" });
  setMaterialTextFieldValue(getMaterialTextField(region, "Provider ID"), "agent"); setMaterialTextFieldValue(getMaterialTextField(region, "API key"), "key");
  fireEvent.click(getMaterialButton(region, "Enroll and test key"));
  expect(await screen.findByText(/outcome may have committed.*Inspect the refreshed graph/)).toBeInTheDocument();
  expect(getMaterialButton(region, "Credential status")).toBeInTheDocument();
  vi.restoreAllMocks();
});

test("failed refresh does not claim the ambiguous offer outcome is known", async () => {
  const base = configGraphFixture(); const p = base.resources.find(r => r.kind === "provider")!;
  const graph = configGraphFixture({ resources: [...base.resources, { ...p, id: "agent", value: { protocol: "acp", acp: { runner_id: "runner" } } }] });
  vi.spyOn(configGraph, "getConfigGraph").mockResolvedValueOnce(graph).mockRejectedValue(new Error("offline"));
  vi.spyOn(globalThis, "fetch").mockRejectedValue(new TypeError("Connection lost"));
  renderWithConsoleProviders(<ModelsProvidersPage />); await screen.findByText("ACP management");
  const region = screen.getByRole("region", { name: "ACP management" }); const select = getMaterialSelect(region, "ACP provider");
  act(() => { Object.defineProperty(select, "value", { configurable: true, writable: true, value: "agent" }); select.dispatchEvent(new Event("change")); });
  setMaterialTextFieldValue(getMaterialTextField(region, "Exact model option"), "vendor/model"); fireEvent.click(getMaterialButton(region, "Verify and enable offer"));
  expect(await screen.findByText(/Could not refresh the graph.*outcome may have committed/)).toBeInTheDocument();
  vi.restoreAllMocks();
});

test("provider selection is fenced while an ACP request is pending", async () => {
  const base = configGraphFixture(); const p = base.resources.find(r => r.kind === "provider")!;
  const graph = configGraphFixture({ resources: [...base.resources, { ...p, id: "one", value: { protocol: "acp", acp: { runner_id: "runner" } } }, { ...p, id: "two", value: { protocol: "acp", acp: { runner_id: "runner" } } }] });
  vi.spyOn(configGraph, "getConfigGraph").mockResolvedValue(graph);
  let finish!: (response: Response) => void;
  vi.spyOn(globalThis, "fetch").mockImplementation(() => new Promise(resolve => { finish = resolve; }));
  renderWithConsoleProviders(<ModelsProvidersPage />); await screen.findByText("ACP management");
  const region = screen.getByRole("region", { name: "ACP management" }); const select = getMaterialSelect(region, "ACP provider");
  act(() => { Object.defineProperty(select, "value", { configurable: true, writable: true, value: "one" }); select.dispatchEvent(new Event("change")); });
  fireEvent.click(getMaterialButton(region, "Credential status"));
  await waitFor(() => expect((select as unknown as HTMLElement & { disabled: boolean }).disabled).toBe(true));
  act(() => { select.value = "two"; select.dispatchEvent(new Event("change")); });
  await act(async () => finish(new Response(JSON.stringify({ instances: [] }), { status: 200, headers: { "Content-Type": "application/json" } })));
  expect(await screen.findByText("Credential status: []")).toBeInTheDocument();
  expect(select.value).toBe("one");
  vi.restoreAllMocks();
});
