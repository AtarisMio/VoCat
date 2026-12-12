import { expect, test, type Page } from "@playwright/test";

const routePath = "/api/settings/yak-push";
const fixtureConfig = JSON.stringify({ token: "fixture-call-token", alert_token: "fixture-sms-token", push_secret: "fixture-encryption-key" }, null, 2);
const maskedConfig = {
  token: "••••4e7f",
  alert_token: "••••9a1c",
  push_secret: "••••••••",
  endpoint: "https://api.push.apple.com",
  environment: "production",
  topic: "com.yakteam.phone.voip",
};

async function mockSettings(page: Page) {
  await page.context().addInitScript(() => localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now())));
  let status = { available: true, configured: false, calls_enabled: false, sms_enabled: false, state: "unconfigured" };
  const saves: unknown[] = [];
  const tests: { kind: string }[] = [];
  await page.route("**/api/**", async (route) => {
    const request = route.request();
    let data: unknown = {};
    switch (new URL(request.url()).pathname) {
      case "/api/auth/session":
        data = { authenticated: true, username: "admin", role: "Administrator", csrf_token: "mock-csrf" };
        break;
      case "/api/settings/preferences":
        data = { language: "zh" };
        break;
      case "/api/settings/security":
        data = { mode: "internal", allowed_cidrs: [], trust_proxy_headers: false };
        break;
      case "/api/settings/tokens":
        data = { tokens: [] };
        break;
      case "/api/devices":
        data = { devices: [] };
        break;
      case "/api/extensions":
        data = [];
        break;
      case "/api/settings/notifications/qqbot/bind":
        data = null;
        break;
      case "/api/settings/sso":
        await route.fulfill({ status: 503, json: { error: { code: "unavailable" } } });
        return;
      case routePath:
        if (request.method() === "PUT") {
          const body = request.postDataJSON();
          saves.push(body);
          status = { ...status, configured: true, calls_enabled: body.calls_enabled, sms_enabled: body.sms_enabled, state: "applying" };
        } else {
          if (status.state === "applying") status = { ...status, state: "ready" };
        }
        data = status.configured ? { ...status, masked_config: maskedConfig } : status;
        break;
      case `${routePath}/test`: {
        expect(request.method()).toBe("POST");
        const { kind } = request.postDataJSON();
        expect(["message", "call"]).toContain(kind);
        tests.push(request.postDataJSON());
        if (tests.filter((submission) => submission.kind === "call").length > 1) {
          await route.fulfill({ status: 409, json: { error: { code: "yak_test_busy" } } });
          return;
        }
        data = { kind, success: true };
        break;
      }
    }
    await route.fulfill({ json: { data } });
  });
  return { saves, tests };
}

test("saves YakPhone export over HTTPS and updates only toggles when the export is blank", async ({ page }) => {
  const { saves } = await mockSettings(page);
  await page.goto("/settings");

  const card = page.getByRole("region", { name: /YakPhone 自建推送/ });
  const config = card.getByRole("textbox", { name: "YakPhone 导出的配置 JSON" });
  const save = card.getByRole("button", { name: "保存 YakPhone 推送配置" });
  await expect(save).toBeDisabled();
  await config.fill(fixtureConfig);
  await save.click();
  await expect(card.getByText("正在应用自建推送配置…")).toBeVisible();
  await expect(config).toHaveValue("");
  await expect(card.getByText("自建推送配置已就绪")).toBeVisible();
  expect(saves).toEqual([{ config_json: fixtureConfig, calls_enabled: true, sms_enabled: true }]);

  await page.reload();
  await expect(config).toHaveValue("");
  await expect(card.getByText("自建推送配置已就绪")).toBeVisible();
  await expect(card.getByRole("heading", { name: "已保存的配置（脱敏）" })).toBeVisible();
  for (const value of Object.values(maskedConfig)) {
    await expect(card.getByText(value, { exact: true })).toBeVisible();
  }
  await expect(card.getByText(/fixture-(call-token|sms-token|encryption-key)/)).toHaveCount(0);
  await card.getByRole("switch", { name: "短信提醒" }).click();
  await save.click();
  await expect.poll(() => saves.length).toBe(2);
  expect(saves[1]).toEqual({ calls_enabled: true, sms_enabled: false });
});

test("allows lock-screen and legacy call tests without a SIP target but disables SIP messages", async ({ page }) => {
  const { saves, tests } = await mockSettings(page);
  await page.goto("/settings");

  const card = page.getByRole("region", { name: /YakPhone 自建推送/ });
  const testMessage = card.getByRole("button", { name: "发送测试消息" });
  const testAlert = card.getByRole("button", { name: "测试锁屏提醒" });
  const testCall = card.getByRole("button", { name: "拨打测试电话" });
  const save = card.getByRole("button", { name: "保存 YakPhone 推送配置" });
  await expect(testMessage).toBeDisabled();
  await expect(testAlert).toBeDisabled();
  await expect(testCall).toBeDisabled();

  const config = card.getByRole("textbox", { name: "YakPhone 导出的配置 JSON" });
  await config.fill(fixtureConfig);
  await save.click();
  await expect(testAlert).toBeEnabled();
  await expect(testMessage).toBeDisabled();
  await testAlert.click();
  await expect(card.getByText("锁屏提醒已提交给推送服务。")).toBeVisible();
  await testCall.click();
  await expect(card.getByText("测试电话已接通。")).toBeVisible();
  expect(tests).toEqual([{ kind: "message" }, { kind: "call" }]);
  expect(saves).toHaveLength(1);
  await testCall.click();
  await expect(card.getByRole("alert")).toHaveText("SIP 分机正在通话，请稍后再拨打测试电话。");

  await card.getByRole("switch", { name: "短信提醒" }).click();
  await save.click();
  await expect(testMessage).toBeDisabled();
  await expect(testCall).toBeEnabled();
  await expect(testAlert).toBeDisabled();
});

test("does not accept push credentials over HTTP", async ({ page }) => {
  const { saves, tests } = await mockSettings(page);
  await page.goto("http://vocat.test:17477/settings");

  const card = page.getByRole("region", { name: /YakPhone 自建推送/ });
  await expect(card.getByText("请通过 HTTPS 打开 VoCat，再输入或保存推送配置。")).toBeVisible();
  await expect(card.getByRole("textbox", { name: "YakPhone 导出的配置 JSON" })).toBeDisabled();
  await expect(card.getByRole("button", { name: "保存 YakPhone 推送配置" })).toBeDisabled();
  await expect(card.getByRole("button", { name: "发送测试消息" })).toBeDisabled();
  await expect(card.getByRole("button", { name: "测试锁屏提醒" })).toBeDisabled();
  await expect(card.getByRole("button", { name: "拨打测试电话" })).toBeDisabled();
  expect(saves).toEqual([]);
  expect(tests).toEqual([]);
});
