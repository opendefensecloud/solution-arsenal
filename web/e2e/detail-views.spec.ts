// web/e2e/detail-views.spec.ts
import { test, expect, type Page } from "@playwright/test";

const NS = "default";
const NOW = "2026-01-15T10:00:00.000Z";

const MOCK_AUTH = {
  authenticated: true,
  username: "admin@solar.local",
  groups: ["system:masters"],
  canImpersonate: false,
  canListAllNamespaces: false,
};

const MOCK_NAMESPACES = { items: [{ metadata: { name: NS } }] };

const RELEASE = {
  metadata: { name: "e2e-release", namespace: NS, creationTimestamp: NOW },
  spec: { componentVersionRef: { name: "e2e-component-v1" } },
  status: {
    conditions: [
      {
        type: "ComponentVersionResolved",
        status: "True",
        lastTransitionTime: NOW,
        reason: "Resolved",
        message: "",
      },
    ],
  },
};

const TARGET = {
  metadata: {
    name: "e2e-target",
    namespace: NS,
    creationTimestamp: NOW,
    labels: { env: "prod" },
  },
  spec: { renderRegistryRef: { name: "deploy-registry" } },
  status: {
    conditions: [
      {
        type: "ReleasesRendered",
        status: "True",
        lastTransitionTime: NOW,
        reason: "Rendered",
        message: "",
      },
      {
        type: "BootstrapReady",
        status: "True",
        lastTransitionTime: NOW,
        reason: "Ready",
        message: "",
      },
    ],
    resolvedBindings: [
      {
        namespace: NS,
        name: "e2e-target-e2e-release",
        uniqueName: "e2e-release",
      },
    ],
  },
};

const RELEASE_BINDING = {
  metadata: {
    name: "e2e-target-e2e-release",
    namespace: NS,
    creationTimestamp: NOW,
  },
  spec: {
    releaseRef: { name: RELEASE.metadata.name },
    targetRef: { name: TARGET.metadata.name },
  },
  status: { conditions: [] },
};

function list<T>(items: T[]) {
  return { items };
}

async function seedMocks(page: Page) {
  await page.addInitScript(() => {
    localStorage.setItem("solar-ui-selected-namespace", "default");
  });

  await page.route(
    (url) => url.pathname.startsWith("/api/"),
    (route) => {
      const { pathname: p } = new URL(route.request().url());

      if (p === "/api/auth/me") return route.fulfill({ json: MOCK_AUTH });
      if (p === "/api/namespaces")
        return route.fulfill({ json: MOCK_NAMESPACES });

      // SSE — return an empty stream so EventSource connects cleanly
      if (p.endsWith("/events"))
        return route.fulfill({
          status: 200,
          headers: {
            "Content-Type": "text/event-stream",
            "Cache-Control": "no-cache",
          },
          body: "",
        });

      // Detail routes
      if (p === `/api/namespaces/${NS}/targets/${TARGET.metadata.name}`)
        return route.fulfill({ json: TARGET });
      if (p === `/api/namespaces/${NS}/releases/${RELEASE.metadata.name}`)
        return route.fulfill({ json: RELEASE });
      if (p === `/api/namespaces/${NS}/releasebindings/${RELEASE_BINDING.metadata.name}`)
        return route.fulfill({ json: RELEASE_BINDING });
      // The bound release row's version label.
      if (p === `/api/namespaces/${NS}/componentversions/e2e-component-v1`)
        return route.fulfill({
          json: {
            metadata: { name: "e2e-component-v1", namespace: NS, creationTimestamp: NOW },
            spec: {
              componentName: "e2e/component",
              scheme: "oci",
              registry: "registry.solar.local",
              repository: "component",
              tag: "1.0.0",
            },
          },
        });

      // Namespace-scoped list routes
      if (p === `/api/namespaces/${NS}/targets`)
        return route.fulfill({ json: list([TARGET]) });
      if (p === `/api/namespaces/${NS}/releasebindings`)
        return route.fulfill({ json: list([RELEASE_BINDING]) });
      if (p === `/api/namespaces/${NS}/rendertasks`)
        return route.fulfill({ json: list([]) });
      if (p === `/api/namespaces/${NS}/registrybindings`)
        return route.fulfill({ json: list([]) });

      // All-namespace list routes → 403: the UI must pick a namespace first.
      if (
        p === "/api/targets" ||
        p === "/api/releases" ||
        p === "/api/releasebindings" ||
        p === "/api/rendertasks"
      )
        return route.fulfill({ status: 403, body: "Forbidden" });

      // Catch-all: fail loudly so missing fixtures surface immediately.
      return route.fulfill({ status: 500, body: `Unexpected route: ${p}` });
    },
  );
}

test.describe("resource detail views", () => {
  test("target detail shows conditions and navigates to its bound release", async ({
    page,
  }) => {
    await seedMocks(page);

    await page.goto("/targets");
    await expect(page.getByRole("heading", { name: "Targets" })).toBeVisible();

    // The seeded target must be present, missing fixture fails here.
    const rows = page.locator("main button.bg-card");
    await expect(rows).toHaveCount(1);
    await rows.first().click();

    // Landed on the target detail page.
    await expect(page).toHaveURL(/\/targets\/default\/e2e-target/);
    await expect(
      page.getByRole("heading", { name: "Conditions" }),
    ).toBeVisible();

    // The seeded target has conditions, so the table renders unconditionally.
    await expect(
      page.getByRole("columnheader", { name: "Last Transition" }),
    ).toBeVisible();
    await expect(page.getByText("ReleasesRendered")).toBeVisible();

    // The bound release link navigates to the release detail page.
    const releaseLink = page.locator('a[href^="/releases/"]').first();
    await expect(releaseLink).toBeVisible();
    await releaseLink.click();
    await expect(page).toHaveURL(/\/releases\/default\/e2e-release/);
    await expect(
      page.getByRole("heading", { name: "e2e-release" }),
    ).toBeVisible();
  });
});

test.describe("YAML editor", () => {
  const targetPath = `/targets/${NS}/${TARGET.metadata.name}`;
  const targetAPI = `/api/namespaces/${NS}/targets/${TARGET.metadata.name}`;

  test.use({
    storageState: { cookies: [], origins: [] },
    permissions: ["clipboard-read", "clipboard-write"],
  });
  test.beforeEach(({ page }) => seedMocks(page));

  test("views and edits target userdata YAML", async ({ page }) => {
    const patches: unknown[] = [];
    await page.route(
      (url) => url.pathname === targetAPI,
      (route) => {
        const request = route.request();
        const isPatch = request.method() === "PATCH";
        if (isPatch) patches.push(request.postDataJSON());
        return route.fulfill({
          json: { ...TARGET, spec: { ...TARGET.spec, userdata: { replicas: isPatch ? 3 : 2 } } },
        });
      },
    );

    await page.goto(targetPath);
    const viewerLabel = "User Data";
    const preview = page.getByRole("textbox", { name: viewerLabel });
    const row = preview.locator(".cm-line");
    await expect(row).toHaveText(["replicas: 2"]);
    const bounds = (await row.boundingBox())!;
    await page.mouse.click(bounds.x + 55, bounds.y + bounds.height + 2);
    await preview.press("ControlOrMeta+c");
    await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe("replicas: 2");
    await page.getByRole("button", { name: `Maximize ${viewerLabel}` }).click();
    const viewerDialog = page.getByRole("dialog", { name: viewerLabel, exact: true });
    const viewer = viewerDialog.getByRole("textbox", { name: viewerLabel });
    await expect(viewer).toBeFocused();
    await expect(viewer).toHaveAttribute("aria-readonly", "true");
    await expect(viewer).toHaveAttribute("contenteditable", "false");
    await viewer.press("x");
    await expect(viewer).toHaveText("replicas: 2");
    await viewerDialog.getByRole("button", { name: `Restore ${viewerLabel}` }).click();
    await expect(viewerDialog).toBeHidden();
    await expect(preview).toBeFocused();

    await page.getByRole("button", { name: "Edit", exact: true }).click();
    const parent = page.getByRole("dialog", { name: `Edit ${TARGET.metadata.name}` });
    const label = "Userdata (YAML)";
    const editor = parent.getByRole("textbox", { name: label });
    const save = parent.getByRole("button", { name: "Save" });
    const cancel = parent.getByRole("button", { name: "Cancel" });

    const maximize = parent.getByRole("button", { name: `Maximize ${label}` });
    await maximize.focus();
    await page.keyboard.press("Tab");
    await expect(editor).toBeFocused();
    await page.keyboard.press("Tab");
    await expect(cancel).toBeFocused();
    await maximize.click();
    const fullscreen = page.getByRole("dialog", { name: label });
    const expandedEditor = fullscreen.getByRole("textbox", { name: label });
    await expect(expandedEditor).toHaveText(/^replicas: 2$/);
    await expandedEditor.fill("replicas: [");
    await expect(fullscreen.getByRole("status")).toHaveText(/flow sequence/i);
    await fullscreen.getByRole("button", { name: `Restore ${label}` }).click();
    await expect(fullscreen).toBeHidden();
    await expect(editor).toBeFocused();
    await save.click();
    await expect(editor).toHaveAccessibleDescription(/flow sequence/i);
    expect(patches).toEqual([]);

    await maximize.click();
    await expect(expandedEditor).toBeFocused();
    await page.keyboard.press("Tab");
    await expect(expandedEditor).toHaveText(/^  replicas: \[$/);
    await page.keyboard.press("Escape");
    await expect(fullscreen).toBeHidden();
    await expect(editor).toBeFocused();
    await page.keyboard.press("Tab");
    await expect(cancel).toBeFocused();
    await page.keyboard.press("Shift+Tab");
    await page.keyboard.press("ControlOrMeta+a");
    await page.keyboard.type("replicas: 3");

    await save.click();
    await expect(parent).toBeHidden();
    expect(patches).toEqual([
      [{ op: "add", path: "/spec/userdata", value: { replicas: 3 } }],
    ]);
  });

  test("types a second YAML line in initially empty target userdata", async ({ page }) => {
    await page.goto(targetPath);
    await page.getByRole("button", { name: "Edit", exact: true }).click();
    const dialog = page.getByRole("dialog", { name: `Edit ${TARGET.metadata.name}` });
    const editor = dialog.getByRole("textbox", { name: "Userdata (YAML)" });
    const rows = editor.locator(".cm-line");
    await editor.focus();
    await page.keyboard.type("a: 1");
    await page.keyboard.press("Enter");
    await expect(rows).toHaveCount(2);
    await page.keyboard.type("b: 2");
    await expect(rows).toHaveText(["a: 1", "b: 2"]);
  });

  test("preserves existing and newly typed trailing newlines in target userdata", async ({ page }) => {
    const userdata = { script: "first\nlast\n\n" };
    await page.route(
      (url) => url.pathname === targetAPI,
      (route) =>
        route.fulfill({ json: { ...TARGET, spec: { ...TARGET.spec, userdata } } }),
    );

    await page.goto(targetPath);
    const preview = page.getByRole("textbox", { name: "User Data" });
    await expect(preview.locator(".cm-line")).toHaveCount(4);
    await preview.press("ControlOrMeta+a");
    await preview.press("ControlOrMeta+c");
    await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(
      "script: |+\n  first\n  last\n\n",
    );

    await page.getByRole("button", { name: "Edit", exact: true }).click();
    const dialog = page.getByRole("dialog", { name: `Edit ${TARGET.metadata.name}` });
    const editor = dialog.getByRole("textbox", { name: "Userdata (YAML)" });
    const rows = editor.locator(".cm-line");
    await expect(rows).toHaveCount(4);
    const lastContentRow = rows.nth(3);
    const bounds = (await lastContentRow.boundingBox())!;
    await page.mouse.click(bounds.x + 55, bounds.y + bounds.height + 2);
    await expect(lastContentRow).toHaveClass(/cm-activeLine/);
    for (const key of ["ArrowDown", "ControlOrMeta+End"]) {
      await editor.press(key);
      await expect(lastContentRow).toHaveClass(/cm-activeLine/);
    }
    await editor.press("ControlOrMeta+a");
    await editor.press("ControlOrMeta+v");
    await expect(lastContentRow).toHaveClass(/cm-activeLine/);
    await editor.press("Enter");
    await expect(rows).toHaveCount(5);
    await expect(
      dialog.locator(".cm-lineNumbers .cm-gutterElement:visible").filter({ hasText: /^\d+$/ }),
    ).toHaveText(["1", "2", "3", "4", "5"]);
    const patch = page.waitForRequest(
      (request) => new URL(request.url()).pathname === targetAPI && request.method() === "PATCH",
    );
    await dialog.getByRole("button", { name: "Save" }).click();
    expect((await patch).postDataJSON()).toEqual([
      { op: "add", path: "/spec/userdata", value: { script: userdata.script + "\n" } },
    ]);
  });
});
