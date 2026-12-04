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
  test.use({ storageState: { cookies: [], origins: [] } });

  test.beforeEach(({ page }) => seedMocks(page));

  test("edits and validates YAML fullscreen", async ({ page }) => {
    await page.setViewportSize({ width: 800, height: 600 });
    const patches: unknown[] = [];
    await page.route(
      (url) =>
        url.pathname === `/api/namespaces/${NS}/targets/${TARGET.metadata.name}`,
      (route) => {
        const request = route.request();
        const isPatch = request.method() === "PATCH";
        if (isPatch) patches.push(request.postDataJSON());
        return route.fulfill({
          json: { ...TARGET, spec: { ...TARGET.spec, userdata: { replicas: isPatch ? 3 : 2 } } },
        });
      },
    );

    await page.goto(`/targets/${NS}/${TARGET.metadata.name}`);
    await page.getByRole("button", { name: "Edit", exact: true }).click();
    const parent = page.getByRole("dialog", { name: `Edit ${TARGET.metadata.name}` });
    const label = "Userdata (YAML)";
    const editor = parent.getByRole("textbox", { name: label });
    const maximize = parent.getByRole("button", { name: `Maximize ${label}` });
    const save = parent.getByRole("button", { name: "Save" });
    await expect(editor).toHaveText("replicas: 2");
    const key = editor.locator("span").filter({ hasText: /^replicas$/ });
    await expect(key).toHaveCSS("font-weight", "600");

    await editor.press("ControlOrMeta+Home");
    await editor.press("End");
    await editor.press("0");
    await maximize.click();

    const fullscreen = page.getByRole("dialog", { name: label });
    const expandedEditor = fullscreen.getByRole("textbox", { name: label });
    await expect(expandedEditor).toBeFocused();
    expect(await fullscreen.boundingBox()).toEqual({ x: 0, y: 0, width: 800, height: 600 });
    await expect(expandedEditor).toHaveText("replicas: 20");
    await expandedEditor.press("ControlOrMeta+z");
    await expect(expandedEditor).toHaveText("replicas: 2");

    await expandedEditor.press("ControlOrMeta+a");
    await page.keyboard.insertText("enabled: true\nreplicas: [");
    const squiggle = expandedEditor.locator(".cm-lintRange-error");
    await expect(squiggle).toHaveText("[");
    await expect(squiggle).toHaveCSS("text-decoration-style", "wavy");
    await expandedEditor.press("ArrowUp");
    const errorLine = expandedEditor.locator(".cm-yaml-error-line:not(.cm-activeLine)");
    await expect(errorLine).toHaveText("replicas: [");
    await expect(errorLine).not.toHaveCSS("background-color", "rgba(0, 0, 0, 0)");
    await expandedEditor.press("ControlOrMeta+End");
    await expect(fullscreen.getByRole("status")).toHaveText(/flow sequence/i);
    await expandedEditor.press("Shift+ArrowLeft");
    await fullscreen.getByRole("button", { name: `Restore ${label}` }).click();
    await expect(fullscreen).toBeHidden();
    await expect(maximize).toBeFocused();
    await expect(editor.locator(".cm-yaml-error-line")).toHaveText("replicas: [");
    await maximize.press("Tab");
    await expect(editor).toBeFocused();
    await expect.poll(() => page.evaluate(() => getSelection()?.toString())).toBe("[");
    await save.click();
    await expect(editor).toHaveAttribute("aria-invalid", "true");
    await expect(editor).toHaveAccessibleDescription(/flow sequence/i);
    expect(patches).toEqual([]);

    await maximize.click();
    await expandedEditor.press("ControlOrMeta+a");
    await page.keyboard.insertText("replicas: 3");
    await expandedEditor.press("Escape");
    await expect(fullscreen).toBeHidden();
    await expect(editor).toHaveText("replicas: 3");
    await expect(editor.locator(".cm-lintRange-error, .cm-yaml-error-line")).toHaveCount(0);
    await expect(editor).not.toHaveAttribute("aria-invalid");

    await save.click();
    await expect(parent).toBeHidden();
    expect(patches).toEqual([[{ op: "add", path: "/spec/userdata", value: { replicas: 3 } }]]);
  });

  test("shows a themed caret and guides while Tab indents YAML", async ({
    page,
  }) => {
    await page.emulateMedia({ colorScheme: "light" });
    await page.goto(`/targets/${NS}/${TARGET.metadata.name}`);
    await page.getByRole("button", { name: "Edit", exact: true }).click();
    const dialog = page.getByRole("dialog", { name: `Edit ${TARGET.metadata.name}` });
    const editor = dialog.getByRole("textbox", { name: "Userdata (YAML)" });
    await editor.focus();
    const lightColor = await editor.evaluate((el) => getComputedStyle(el).color);
    await expect(editor).toHaveCSS("caret-color", lightColor);
    await page.emulateMedia({ colorScheme: "dark" });
    await expect(editor).not.toHaveCSS("color", lightColor);
    const darkColor = await editor.evaluate((el) => getComputedStyle(el).color);
    await expect(editor).toHaveCSS("caret-color", darkColor);

    await page.keyboard.insertText("root:\n  leaf: true");
    const leaf = editor.locator(".cm-line").filter({ hasText: "leaf: true" });
    await expect(leaf).toHaveCSS("background-image", /^repeating-linear-gradient/);
    const initialGuideWidth = await leaf.evaluate((el) => getComputedStyle(el).backgroundSize);

    await editor.press("Tab");
    await expect.poll(() => leaf.textContent()).toBe("    leaf: true");
    await expect(leaf).not.toHaveCSS("background-size", initialGuideWidth);
    await editor.press("Shift+Tab");
    await expect.poll(() => leaf.textContent()).toBe("  leaf: true");
    await expect(leaf).toHaveCSS("background-size", initialGuideWidth);

    await editor.press(
      process.platform === "darwin" ? "Shift+Alt+m" : "Control+m",
    );
    await editor.press("Tab");
    await expect(dialog.getByRole("button", { name: "Cancel" })).toBeFocused();
  });
});
