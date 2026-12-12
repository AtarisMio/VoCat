import { expect, test, type Page } from "@playwright/test";

async function prepare(page: Page, language: "en" | "zh" = "en") {
  await page.context().addInitScript(() => localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now())));
  await page.route("**/api/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    let data: unknown = {};
    if (path === "/api/auth/session") {
      data = { authenticated: true, username: "admin", role: "Administrator", csrf_token: "mock-csrf" };
    } else if (path === "/api/settings/preferences") {
      data = { language };
    } else if (path === "/api/devices") {
      data = { devices: [] };
    } else if (path === "/api/extensions") {
      data = [];
    }
    await route.fulfill({ json: { data } });
  });
}

function navigation(page: Page) {
  return page.getByRole("navigation", { name: "Main navigation" });
}

test("Phone is an independent route adjacent to SMS in desktop navigation", async ({ page }) => {
  await prepare(page);
  await page.goto("/sms");

  const nav = navigation(page);
  const phone = nav.getByRole("link", { name: "Phone", exact: true });
  const sms = nav.getByRole("link", { name: "SMS Test", exact: true });
  await expect(sms).toHaveAttribute("aria-current", "page");
  await expect(phone).toBeVisible();
  const links = await nav.getByRole("link").allTextContents();
  expect(links.indexOf("SMS Test")).toBe(links.indexOf("Phone") + 1);

  await phone.click();
  await expect(page).toHaveURL(/\/phone$/);
  await expect(phone).toHaveAttribute("aria-current", "page");
  await expect(sms).not.toHaveAttribute("aria-current", "page");
  await expect(page.getByRole("heading", { name: "Phone", exact: true })).toBeVisible();

  await page.reload();
  await expect(page.getByRole("heading", { name: "Phone", exact: true })).toBeVisible();
});

test("Phone opens from the mobile drawer and is highlighted on reopening it", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 680 });
  await prepare(page, "zh");
  await page.goto("/sms");

  const drawerButton = page.getByRole("button", { name: "收起侧栏" });
  const nav = page.getByRole("navigation", { name: "主导航" });
  await expect(nav).toHaveCount(0);
  await drawerButton.click();
  const phone = nav.getByRole("link", { name: "电话", exact: true });
  await phone.click();
  await expect(page).toHaveURL(/\/phone$/);
  await expect(nav).toHaveCount(0);
  await expect(page.getByRole("heading", { name: "电话", exact: true })).toBeVisible();
  await drawerButton.click();
  await expect(phone).toHaveAttribute("aria-current", "page");
});
