import { expect, test, type Page } from "@playwright/test";

const routePath = "/api/settings/yak-push";
const replayDefaults = {
  auto_replay: true, preview_body: false, retry_unconfirmed: false, retention_days: 7, per_device_limit: 200, poll_seconds: 2, batch_size: 8,
};
const fixtureConfig = JSON.stringify({ token: "fixture-call-token", alert_token: "fixture-sms-token", push_secret: "fixture-encryption-key" }, null, 2);
const maskedConfig = {
  token: "••••4e7f",
  alert_token: "••••9a1c",
  push_secret: "••••••••",
  endpoint: "https://api.push.apple.com",
  environment: "production",
  topic: "com.yakteam.phone.voip",
};

async function mockSettings(page: Page, available = true) {
  await page.context().addInitScript(() => localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now())));
  let status = { available, configured: false, calls_enabled: false, sms_enabled: false, state: "unconfigured" };
  const replay = { ...replayDefaults, pending_count: 12 };
  const replaySaves: unknown[] = [];
  const replayRequests: string[] = [];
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
      case `${routePath}/replay`:
        replayRequests.push(request.method());
        if (request.method() === "PUT") {
          const body = request.postDataJSON();
          replaySaves.push(body);
          Object.assign(replay, body);
        }
        data = replay;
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
  return { saves, tests, replay, replaySaves, replayRequests };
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
  const { saves, tests, replayRequests } = await mockSettings(page);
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
  expect(replayRequests).toEqual([]);
});

test("saves offline SMS replay separately and refreshes the pending count without losing drafts", async ({ page }) => {
  const { replay, replaySaves, saves } = await mockSettings(page);
  await page.goto("/settings");
  const form = page.getByRole("form", { name: "离线短信补发" });
  const config = page.getByRole("textbox", { name: "YakPhone 导出的配置 JSON" });
  const auto = form.getByRole("switch", { name: "自动补发" });
  const retry = form.getByRole("switch", { name: "未确认时重试一次" });
  const days = form.getByRole("spinbutton", { name: "保留天数" });
  const limit = form.getByRole("spinbutton", { name: "每台设备上限" });
  const seconds = form.getByRole("spinbutton", { name: "检查间隔" });
  const batch = form.getByRole("spinbutton", { name: "每批条数" });
  const save = form.getByRole("button", { name: "保存补发设置" });
  await expect(form.getByText("待发 12 条")).toBeVisible();
  await expect(auto).toBeChecked();
  await expect(retry).not.toBeChecked();
  await config.fill(fixtureConfig);
  await auto.click();
  await retry.click();
  await days.fill("3");
  await limit.fill("100");
  await seconds.fill("10");
  await batch.fill("4");
  await expect(form.getByText(/保留.*锁屏提醒.*在线/)).toBeVisible();
  await expect(form.getByText(/可能.*重复短信/)).toBeVisible();
  await expect(form.getByText(/自动移除.*VoCat.*原短信/)).toBeVisible();
  replay.pending_count = 9;
  await form.getByRole("button", { name: "刷新待发数" }).click();
  await expect(form.getByText("待发 9 条")).toBeVisible();
  await expect(days).toHaveValue("3");
  await expect(retry).toBeChecked();
  await save.click();
  await expect(form.getByText("补发设置已保存。")).toBeVisible();
  expect(replaySaves).toEqual([{
    auto_replay: false, preview_body: false, retry_unconfirmed: true, retention_days: 3, per_device_limit: 100, poll_seconds: 10, batch_size: 4,
  }]);
  await form.getByRole("button", { name: "恢复默认" }).click();
  await expect(days).toHaveValue("7");
  await expect(auto).toBeChecked();
  await expect(retry).not.toBeChecked();
  expect(replaySaves).toHaveLength(1);
  await save.click();
  await expect.poll(() => replaySaves[1]).toEqual(replayDefaults);
  await expect(config).toHaveValue(fixtureConfig);
  expect(saves).toEqual([]);
});

test("opts in to lock screen SMS previews without sending a test or replacing credentials", async ({ page }) => {
  const { replaySaves, saves, tests } = await mockSettings(page);
  await page.goto("/settings");
  const form = page.getByRole("form", { name: "离线短信补发" });
  const preview = form.getByRole("switch", { name: "锁屏预览短信正文" });
  const save = form.getByRole("button", { name: "保存补发设置" });
  await expect(preview).not.toBeChecked();
  await expect(form.getByText(/验证码.*APNs.*push_secret/)).toBeVisible();
  await preview.click();
  await expect(preview).toBeChecked();
  await form.getByRole("button", { name: "刷新待发数" }).click();
  await save.click();
  await expect(form.getByText("补发设置已保存。")).toBeVisible();
  expect(replaySaves).toEqual([{ ...replayDefaults, preview_body: true }]);
  await page.reload();
  await expect(preview).toBeChecked();
  await form.getByRole("button", { name: "恢复默认" }).click();
  await expect(preview).not.toBeChecked();
  await save.click();
  await expect.poll(() => replaySaves[1]).toEqual(replayDefaults);
  expect(saves).toEqual([]);
  expect(tests).toEqual([]);
});

test("omits the preview option on servers that only understand the original six settings", async ({ page }) => {
  const { replay, replaySaves } = await mockSettings(page);
  Reflect.deleteProperty(replay, "preview_body");
  await page.goto("/settings");
  const form = page.getByRole("form", { name: "离线短信补发" });
  await expect(form.getByText("待发 12 条")).toBeVisible();
  await form.getByRole("button", { name: "恢复默认" }).click();
  await expect(form.getByRole("switch", { name: "锁屏预览短信正文" })).toHaveCount(0);
  await form.getByRole("button", { name: "保存补发设置" }).click();
  await expect(form.getByText("补发设置已保存。")).toBeVisible();
  const { preview_body: _preview, ...legacy } = replayDefaults;
  expect(replaySaves).toEqual([legacy]);
});

test("checks replay limits and fits a narrow phone screen", async ({ page }, testInfo) => {
  await page.setViewportSize({ width: 375, height: 812 });
  const { replaySaves } = await mockSettings(page);
  await page.goto("/settings");
  const form = page.getByRole("form", { name: "离线短信补发" });
  const save = form.getByRole("button", { name: "保存补发设置" });
  await expect(form.getByText("待发 12 条")).toBeVisible();
  for (const [label, max] of [["保留天数", 90], ["每台设备上限", 2000], ["检查间隔", 300], ["每批条数", 50]] as const) {
    const input = form.getByRole("spinbutton", { name: label });
    for (const value of ["", "0", "1.5", String(max + 1)]) {
      await input.fill(value);
      await expect(save).toBeDisabled();
    }
    await input.fill("1");
    await expect(save).toBeEnabled();
    await input.fill(String(max));
    await expect(save).toBeEnabled();
  }
  const clipped = await form.evaluate(node => Array.from(node.querySelectorAll("input,button")).some(control => {
    const bounds = control.getBoundingClientRect();
    return bounds.left < 0 || bounds.right > window.innerWidth || control.scrollWidth > control.clientWidth;
  }));
  expect(clipped).toBe(false);
  await form.screenshot({ path: testInfo.outputPath("mobile-replay.png") });
  await save.click();
  await expect.poll(() => replaySaves[0]).toEqual({
    ...replayDefaults, retention_days: 90, per_device_limit: 2000, poll_seconds: 300, batch_size: 50,
  });
});

test("isolates replay errors from push settings and preserves changes on a failed save", async ({ page }) => {
  const { saves } = await mockSettings(page);
  const path = "**/api/settings/yak-push/replay";
  const failure = { status: 503, json: { error: { code: "failed", message: "private-detail" } } };
  await page.route(path, route => route.fulfill(failure), { times: 1 });
  await page.goto("/settings");
  const form = page.getByRole("form", { name: "离线短信补发" });
  await expect(form.getByText("读取补发设置失败，请重试。")).toBeVisible();
  await page.getByRole("textbox", { name: "YakPhone 导出的配置 JSON" }).fill(fixtureConfig);
  await page.getByRole("button", { name: "保存 YakPhone 推送配置" }).click();
  await expect.poll(() => saves.length).toBe(1);
  await form.getByRole("button", { name: "重新加载" }).click();
  const days = form.getByRole("spinbutton", { name: "保留天数" });
  await days.fill("1");
  await page.route(path, route => route.fulfill(failure), { times: 1 });
  await form.getByRole("button", { name: "保存补发设置" }).click();
  await expect(form.getByText("保存补发设置失败，请重试。")).toBeVisible();
  await expect(days).toHaveValue("1");
  await expect(form).not.toContainText("private-detail");
});

test("does not request replay settings without self-hosted push", async ({ page }) => {
  const { replayRequests } = await mockSettings(page, false);
  await page.goto("/settings");
  await expect(page.getByText("当前部署未启用 YakPhone 自建推送。")).toBeVisible();
  await expect(page.getByRole("form", { name: "离线短信补发" })).toHaveCount(0);
  expect(replayRequests).toEqual([]);
});

const devicesPath = "**/api/settings/yak-push/devices";

async function mockYakDevices(page: Page, clipboard = true) {
  const push = await mockSettings(page);
  await page.addInitScript(enabled => {
    const copies: string[] = [];
    Object.defineProperty(navigator, "clipboard", { value: {
      writeText: async (value: string) => {
        if (!enabled) throw new Error();
        copies.push(value);
      },
      readText: async () => copies.join(","),
    } });
  }, clipboard);
  await page.route("**/api/settings/sip", route => route.fulfill({ json: { data: {
    configured: true, enabled: true, transport: "tls", extension: "7001", account_enabled: true, device_id: "usb-1",
    additional_extensions: [{ extension: "7002", enabled: true, device_id: "usb-2" }],
  } } }));
  await page.route("**/api/settings/yak-push", route => route.fulfill({ json: { data: {
    available: true, configured: true, state: "ready", calls_enabled: true, sms_enabled: true, masked_config: maskedConfig,
  } } }));
  const primary = {
    id: "primary", name: "主设备", calls_enabled: true, sms_enabled: true, preview_body: true, extensions: [] as string[],
    masked_config: maskedConfig, callback_enabled: false, last_report_at: "",
  };
  const registry = { callback_available: true, devices: [primary] };
  const changes: unknown[] = [];
  await page.route(devicesPath, async route => {
    const req = route.request();
    expect(new URL(req.url()).search).toBe("");
    let callback_url: string | undefined;
    if (req.method() !== "GET") {
      const body = req.postDataJSON();
      changes.push(body);
      const entry = registry.devices.find(row => row.id === body.id)!;
      if (req.method() === "PUT") {
        const { config_json: _, ...rest } = body;
        if (entry) Object.assign(entry, rest);
        else registry.devices.push({ ...primary, ...rest, id: "fixture-device" });
      } else if (body.action === "remove") {
        registry.devices = registry.devices.filter(row => row !== entry);
      } else {
        entry.callback_enabled = body.action !== "revoke";
        if (entry.callback_enabled) callback_url = "https://callback.example.test/mock/" + body.action + "/" + body.id;
      }
    }
    await route.fulfill({ json: { data: { ...registry, callback_url } } });
  });
  return { ...push, registry, changes, section: page.getByRole("region", { name: "Apple 接收设备" }) };
}

test("manages each Apple receiver independently with explicit extension and preview consent", async ({ page }, testInfo) => {
  await page.setViewportSize({ width: 375, height: 812 });
  const { changes, section, tests, saves } = await mockYakDevices(page);
  await page.goto("/settings");
  const primary = section.getByRole("article", { name: "主设备" });
  await expect(primary.getByText("所有分机")).toBeVisible();
  await expect(primary.getByRole("button", { name: "移除接收设备" })).toHaveCount(0);
  await primary.getByRole("button", { name: "编辑" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByLabel("此设备的 YakPhone 配置 JSON")).toHaveCount(0);
  await dialog.getByLabel("设备名称").fill("Phone");
  const save = dialog.getByRole("button", { name: "保存接收设备" });
  await save.click();
  await expect(section.getByRole("article", { name: "Phone" })).toBeVisible();
  expect(changes[0]).toEqual({ id: "primary", name: "Phone", calls_enabled: true, sms_enabled: true,
    preview_body: true, extensions: [], config_json: "" });
  await section.getByRole("button", { name: "添加接收设备" }).click();
  await dialog.getByLabel("设备名称").fill("iPad");
  await expect(save).toBeDisabled();
  const exportBox = dialog.getByLabel("此设备的 YakPhone 配置 JSON");
  await exportBox.fill(fixtureConfig);
  await dialog.getByRole("checkbox", { name: /所有分机/ }).uncheck();
  await expect(save).toBeDisabled();
  await dialog.getByRole("checkbox", { name: /7002/ }).check();
  await dialog.getByRole("switch", { name: "来电唤醒" }).click();
  await expect(dialog.getByRole("switch", { name: "锁屏预览短信正文" })).not.toBeChecked();
  await dialog.getByRole("switch", { name: "锁屏预览短信正文" }).click();
  await save.click();
  const tablet = section.getByRole("article", { name: "iPad" });
  await expect(tablet.getByText(/7002/)).toBeVisible();
  expect(changes[1]).toEqual({ id: "", name: "iPad", calls_enabled: false, sms_enabled: true, preview_body: true,
    extensions: ["7002"], config_json: fixtureConfig });
  await expect(tablet.getByText("短信提醒")).toBeVisible();
  await expect(tablet.getByText("短信预览")).toHaveCount(0);
  const replay = page.getByRole("form", { name: "离线短信补发" });
  await replay.getByRole("switch", { name: "锁屏预览短信正文" }).click();
  await replay.getByRole("button", { name: "保存补发设置" }).click();
  await expect(tablet.getByText("短信预览")).toBeVisible();
  await tablet.getByRole("button", { name: "编辑" }).click();
  await expect(exportBox).toHaveValue("");
  await expect(dialog.getByRole("checkbox", { name: /7002/ })).toBeChecked();
  await dialog.getByRole("button", { name: "取消" }).click();
  await section.screenshot({ path: testInfo.outputPath("yak-devices-mobile.png") });
  expect(await section.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
  await tablet.getByRole("button", { name: "移除接收设备" }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: "移除接收设备" }).click();
  await expect(tablet).toHaveCount(0);
  expect(changes[2]).toEqual({ id: "fixture-device", action: "remove" });
  expect(await page.evaluate(() => JSON.stringify([sessionStorage, localStorage]))).not.toContain("fixture-call-token");
  expect(saves).toEqual([]);
  expect(tests).toEqual([]);
});

test("keeps callback URLs private and requires confirmation before rotation or revocation", async ({ page }) => {
  const { registry, changes, section, tests } = await mockYakDevices(page);
  await page.goto("/settings");
  await expect(section.getByText(/voip_token.*alert_token/)).toBeVisible();
  const copy = section.getByRole("button", { name: "生成并复制回调地址" });
  await expect(copy).toBeVisible();
  expect(changes).toEqual([]);
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe("");
  await copy.click();
  await expect(section.getByText("回调地址已复制，请在对应设备的 YakPhone 中粘贴并保存。")).toBeVisible();
  await section.getByRole("button", { name: "重置并复制" }).click();
  const confirm = page.getByRole("alertdialog");
  await confirm.getByRole("button", { name: "取消" }).click();
  expect(changes).toEqual([{ id: "primary", action: "copy" }]);
  await section.getByRole("button", { name: "重置并复制" }).click();
  await confirm.getByRole("button", { name: "重置并复制" }).click();
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toEqual(
    "https://callback.example.test/mock/copy/primary,https://callback.example.test/mock/rotate/primary");
  registry.devices[0].last_report_at = "2026-01-01T01:20:00Z";
  await section.getByRole("button", { name: "刷新设备列表" }).click();
  await expect(section.getByText(/最近上报/)).toBeVisible();
  await section.getByRole("button", { name: "撤销回调" }).click();
  await confirm.getByRole("button", { name: "撤销回调" }).click();
  await expect(copy).toBeVisible();
  expect(changes).toEqual(["copy", "rotate", "revoke"].map(action => ({ id: "primary", action })));
  expect(await page.evaluate(() => JSON.stringify([sessionStorage, localStorage, document.body.innerHTML])))
    .not.toContain("callback.example.test");
  expect(tests).toEqual([]);
});

test("reveals a callback only on demand after clipboard failure and clears it on close", async ({ page }) => {
  const { section } = await mockYakDevices(page, false);
  await page.goto("/settings");
  await section.getByRole("button", { name: "生成并复制回调地址" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText(/浏览器未允许/)).toBeVisible();
  await expect(dialog.getByRole("textbox")).toHaveCount(0);
  await dialog.getByRole("button", { name: "显示回调地址" }).click();
  await expect(dialog.getByRole("textbox")).toHaveValue("https://callback.example.test/mock/copy/primary");
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  expect(await page.evaluate(() => JSON.stringify([sessionStorage, localStorage, document.body.innerHTML])))
    .not.toContain("callback.example.test");
});

test("handles a disabled callback service and keeps credentials out of errors", async ({ page }) => {
  const { section, registry } = await mockYakDevices(page);
  registry.callback_available = false;
  await page.goto("/settings");
  await expect(section.getByText("当前部署未启用 HTTPS 回调。")).toBeVisible();
  await expect(section.getByRole("button", { name: /复制/ })).toHaveCount(0);
  await section.getByRole("button", { name: "添加接收设备" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("设备名称").fill("New");
  await dialog.getByLabel("此设备的 YakPhone 配置 JSON").fill(fixtureConfig);
  await page.route(devicesPath, route => route.fulfill({ status: 409,
    json: { error: { code: "duplicate_yak_device", message: "private-detail" } } }), { times: 1 });
  await dialog.getByRole("button", { name: "保存接收设备" }).click();
  await expect(dialog.getByRole("alert")).toHaveText("这台设备已添加。请编辑原来的设备。");
  await expect(dialog).not.toContainText("private-detail");
  await dialog.getByRole("button", { name: "取消" }).click();
  await page.route(devicesPath, route => route.fulfill({ status: 404, json: {} }), { times: 1 });
  await section.getByRole("button", { name: "刷新设备列表" }).click();
  await expect(section).toHaveCount(0);
  await expect(page.getByRole("button", { name: "保存 YakPhone 推送配置" })).toBeEnabled();
});
