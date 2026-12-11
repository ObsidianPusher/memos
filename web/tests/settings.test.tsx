import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import copy from "copy-to-clipboard";
import React, { Profiler } from "react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import RelayTestSection from "@/components/Settings/RelayTestSection";
import StorageSection from "@/components/Settings/StorageSection";
import SubscriptionFilterSection from "@/components/Settings/SubscriptionFilterSection";
import WorkspaceSection from "@/components/Settings/WorkspaceSection";
import i18n from "@/i18n";
import en from "@/locales/en.json";
import { workspaceStore } from "@/store/v2";
import { WorkspaceSetting, WorkspaceStorageSetting_StorageType as StorageType } from "@/types/proto/api/v1/workspace_setting_service";

vi.mock("copy-to-clipboard", () => ({ default: vi.fn(() => true) }));

vi.mock("@/grpcweb", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/grpcweb")>();
  return {
    ...actual,
    identityProviderServiceClient: {
      ...actual.identityProviderServiceClient,
      listIdentityProviders: async () => ({ identityProviders: [] }),
    },
  };
});

beforeEach(async () => {
  vi.clearAllMocks();
  workspaceStore.state.setPartial({ settings: [] });
  await i18n.init({ lng: "en", resources: { en: { translation: en } }, fallbackLng: "en" });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function renderSettings(component: React.ReactNode) {
  let commits = 0;
  return render(
    <MemoryRouter>
      <Profiler
        id="settings"
        onRender={() => {
          // Stop a real render loop before it hangs the test process.
          if (++commits > 30) throw new Error("Settings did not settle after 30 commits");
        }}
      >
        {component}
      </Profiler>
    </MemoryRouter>,
  );
}

it("reads relay models without generating and saves the chosen model with credentials", async () => {
  const fetchMock = vi.fn().mockImplementation((url: string, options?: RequestInit) => {
    if (url.endsWith("/models")) return Promise.resolve(Response.json({ models: ["gpt-test-codex", "gpt-other"] }));
    if (options?.method === "POST") return Promise.resolve(Response.json({ id: "relay" }));
    return Promise.resolve(Response.json({ relays: [] }));
  });
  vi.stubGlobal("fetch", fetchMock);
  renderSettings(<RelayTestSection />);
  await screen.findByText("No relays yet");
  expect((screen.getByLabelText("Test schedule") as HTMLSelectElement).value).toBe("900");
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Test relay" } });
  fireEvent.change(screen.getByLabelText("HTTPS API base URL"), { target: { value: "https://example.com/coding/v1" } });
  fireEvent.change(screen.getByLabelText("API Key"), { target: { value: "test-key" } });
  const modelSelect = screen.getByRole("combobox", { name: "Model" });
  expect(fetchMock.mock.calls.some(([url]) => url.endsWith("/models"))).toBe(false);
  fireEvent.mouseDown(modelSelect);
  fireEvent.click(modelSelect);
  fireEvent.click(await screen.findByRole("option", { name: "gpt-other" }));
  expect(fetchMock.mock.calls.some(([url]) => url.endsWith("/run"))).toBe(false);
  fireEvent.change(screen.getByLabelText("Test schedule"), { target: { value: "0" } });
  fireEvent.click(screen.getByRole("button", { name: "Add relay" }));
  await waitFor(() =>
    expect(fetchMock.mock.calls.some(([, options]) => options?.method === "POST" && JSON.parse(options.body).name === "Test relay")).toBe(
      true,
    ),
  );
  const [, request] = fetchMock.mock.calls.find(
    ([, options]) => options?.method === "POST" && JSON.parse(options.body).name === "Test relay",
  )!;
  expect(JSON.parse(request.body)).toMatchObject({
    url: "https://example.com/coding/v1",
    key: "test-key",
    model: "gpt-other",
    interval_seconds: 0,
  });
  await waitFor(() => expect((screen.getByLabelText("API Key") as HTMLInputElement).value).toBe(""));
});

it("edits relay schedules without requiring the stored API key", async () => {
  const relay = {
    id: "relay",
    name: "Existing relay",
    url: "https://example.com/v1",
    model: "gpt-test",
    interval_seconds: 3600,
    tested_at: 0,
  };
  const fetchMock = vi.fn().mockResolvedValue(Response.json({ relays: [relay] }));
  // Return a fresh response for each poll or reload.
  fetchMock.mockImplementation(() => Promise.resolve(Response.json({ relays: [relay] })));
  vi.stubGlobal("fetch", fetchMock);
  renderSettings(<RelayTestSection />);
  await screen.findByText("1. Existing relay");
  fetchMock.mockImplementation((url: string) =>
    Promise.resolve(Response.json(url.endsWith("/key") ? { key: "stored-token" } : { relays: [relay] })),
  );
  fireEvent.click(screen.getByRole("button", { name: "Copy Key" }));
  await waitFor(() => expect(copy).toHaveBeenCalledWith("stored-token"));
  await waitFor(() => expect((screen.getByRole("button", { name: "Edit" }) as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  expect(screen.getByRole("combobox", { name: "Model" }).textContent).toContain("gpt-test");
  expect((screen.getByLabelText("API Key") as HTMLInputElement).value).toBe("");
  fireEvent.change(screen.getByLabelText("Test schedule"), { target: { value: "86400" } });
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() => {
    const request = fetchMock.mock.calls.find(([, options]) => options?.method === "PATCH");
    expect(request).toBeDefined();
    expect(JSON.parse(request![1].body)).toMatchObject({ key: "", interval_seconds: 86400 });
  });
});

it("allows consecutive manual retries for a recently failed relay", async () => {
  const relay = {
    id: "failed-relay",
    name: "Failed relay",
    url: "https://example.com/v1",
    model: "gpt-test",
    interval_seconds: 0,
    tested_at: Math.floor(Date.now() / 1000),
    score: 0,
    error: "HTTP 502",
  };
  const fetchMock = vi
    .fn()
    .mockImplementation((url: string) =>
      Promise.resolve(url.endsWith("/run") ? new Response(null, { status: 204 }) : Response.json({ relays: [relay] })),
    );
  vi.stubGlobal("fetch", fetchMock);
  renderSettings(<RelayTestSection />);
  await screen.findByText("1. Failed relay");
  for (let attempt = 1; attempt <= 2; attempt++) {
    fireEvent.click(screen.getByRole("button", { name: "Test" }));
    await waitFor(() => expect(fetchMock.mock.calls.filter(([url]) => url.endsWith("/run"))).toHaveLength(attempt));
    await waitFor(() => expect((screen.getByRole("button", { name: "Test" }) as HTMLButtonElement).disabled).toBe(false));
  }
});

it("does not copy a key when the key request is rejected", async () => {
  const fetchMock = vi
    .fn()
    .mockImplementation((url: string) =>
      Promise.resolve(
        url.endsWith("/key")
          ? new Response(null, { status: 404 })
          : Response.json({ relays: [{ id: "relay", name: "Relay", model: "gpt-test", tested_at: 0 }] }),
      ),
    );
  vi.stubGlobal("fetch", fetchMock);
  renderSettings(<RelayTestSection />);
  const button = await screen.findByRole("button", { name: "Copy Key" });
  fireEvent.click(button);
  await waitFor(() => expect(fetchMock.mock.calls.some(([url]) => url.endsWith("/key"))).toBe(true));
  await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
  expect(copy).not.toHaveBeenCalled();
});

it("keeps storage selection and edits usable when no storage setting has been saved", () => {
  renderSettings(<StorageSection />);
  fireEvent.click(screen.getByRole("radio", { name: "Local file system" }));
  expect((screen.getByRole("radio", { name: "Local file system" }) as HTMLInputElement).checked).toBe(true);
  const path = screen.getByPlaceholderText("assets/{timestamp}_{filename}");
  fireEvent.change(path, { target: { value: "uploads/{filename}" } });
  expect((path as HTMLInputElement).value).toBe("uploads/{filename}");
  fireEvent.click(screen.getByRole("radio", { name: "S3" }));
  expect((screen.getByRole("radio", { name: "S3" }) as HTMLInputElement).checked).toBe(true);
});

it("keeps system settings editable when no general setting has been saved", async () => {
  renderSettings(<WorkspaceSection />);
  const style = screen.getAllByRole("textbox")[0];
  fireEvent.change(style, { target: { value: "body { color: red; }" } });
  await waitFor(() => expect((style as HTMLTextAreaElement).value).toBe("body { color: red; }"));
});

it("loads arriving storage settings and retains edits through unrelated store updates", () => {
  renderSettings(<StorageSection />);
  act(() =>
    workspaceStore.state.setPartial({
      settings: [
        WorkspaceSetting.fromPartial({
          name: "settings/STORAGE",
          storageSetting: { storageType: StorageType.LOCAL, uploadSizeLimitMb: 32, filepathTemplate: "files/{filename}" },
        }),
      ],
    }),
  );
  const path = screen.getByPlaceholderText("assets/{timestamp}_{filename}");
  expect((path as HTMLInputElement).value).toBe("files/{filename}");
  fireEvent.change(path, { target: { value: "edited/{filename}" } });
  act(() => workspaceStore.state.setPartial({ fontSize: 18 }));
  expect((path as HTMLInputElement).value).toBe("edited/{filename}");
});

it.each(["", "Work nodes, Backup nodes"])("saves a subscription with proxy group %j", async (proxyGroup) => {
  const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(Response.json({ subscriptions: [] })));
  vi.stubGlobal("fetch", fetchMock);
  renderSettings(<SubscriptionFilterSection />);
  await screen.findByText("No subscription rules found.");

  fireEvent.change(screen.getByLabelText("Subscription URL"), { target: { value: "https://example.com/config.yaml" } });
  if (proxyGroup) {
    fireEvent.change(screen.getByLabelText("Proxy groups (optional)"), { target: { value: proxyGroup } });
    fireEvent.change(screen.getByLabelText("Include keywords"), { target: { value: "HK" } });
  }
  fireEvent.click(screen.getByRole("button", { name: /create/i }));

  await waitFor(() => {
    const post = fetchMock.mock.calls.find(([, options]) => options.method === "POST");
    expect(post).toBeDefined();
    expect(JSON.parse(post?.[1].body)).toMatchObject({ proxy_group: proxyGroup, include: proxyGroup ? "HK" : "" });
  });
});
