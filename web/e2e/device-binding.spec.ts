import { expect, test } from "@playwright/test";

test("device settings follow the discovered modem after hot-plug and omit offline paths on save", async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now())));
  const identity = { id: "modem", name: "Test EC20", device_type: "pcie_ec20_ec25" };
  const config = {
    ...identity, modem_imei: "000000000000001", interface: "wwan0", usb_path: "1-8",
    device_backend: "qmi", at_port: "/dev/ttyUSB2", control_device: "/dev/cdc-wdm0",
  };
  const current = { interface: "wwan2", usb_path: "1-3.3", at_port: "/dev/ttyUSB10", control_device: "/dev/cdc-wdm2" };
  const empty = { interface: "", usb_path: "", at_port: "", control_device: "" };
  let connected = true;
  const saved: Record<string, unknown>[] = [];
  await page.route("**/api/**", async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    if (path === "/api/devices/modem" && request.method() === "PUT") {
      saved.push(request.postDataJSON().config);
    }
    const live = {
      ...identity, ...(connected ? current : empty), physical_present: connected,
      running: connected, healthy: connected, modem: { imei: config.modem_imei, iccid: "", cellular_voice_only: connected },
      hardware_driver: connected ? "ec20-native" : undefined,
    };
    const data: Record<string, unknown> = {
      "/api/auth/session": { authenticated: true, username: "admin", role: "Administrator", csrf_token: "mock-csrf" },
      "/api/settings/preferences": { language: "zh" },
      "/api/extensions": [],
      "/api/devices": { devices: [live] },
      "/api/devices/modem/overview": { devices: [live] },
      "/api/devices/modem/config": { config },
    };
    await route.fulfill({ json: { data: data[path] ?? {} } });
  });
  await page.goto("/devices?device=modem&tab=config");
  const field = (label: string) => page.locator(".device-detail-tabs label").filter({ hasText: label }).locator("..").locator("input");
  const save = page.getByRole("button", { name: "保存配置" });
  await expect(page.locator(".device-list-item")).toContainText("modem · wwan2");
  await expect(field("硬件驱动")).toHaveValue("EC20 Native");
  await expect(field("SIM 卡服务")).toHaveValue("蜂窝通话、接收短信");
  await expect(field("网卡接口")).toHaveValue(current.interface);
  await expect(field("设备路径")).toHaveValue(current.usb_path);
  await expect(field("AT 端口")).toHaveValue(current.at_port);
  await expect(field("控制设备")).toHaveValue(current.control_device);
  await save.click();
  await expect.poll(() => saved.length).toBe(1);
  expect(saved[0]).toMatchObject(current);
  await expect(save).toBeEnabled();
  connected = false;
  await page.getByRole("button", { name: "重新扫描" }).click();
  await expect(page.locator(".device-list-item")).toContainText("modem · --");
  await expect(field("硬件驱动")).toHaveCount(0);
  await expect(field("SIM 卡服务")).toHaveCount(0);
  for (const label of ["网卡接口", "设备路径", "AT 端口", "控制设备"]) {
    await expect(field(label)).toHaveValue("");
  }
  await save.click();
  await expect.poll(() => saved.length).toBe(2);
  for (const key of Object.keys(current)) expect(saved[1]).not.toHaveProperty(key);
  await page.route("**/api/devices/modem", route => route.fulfill({
    status: 409, json: { error: { code: "sip_device_in_use", message: "SIP account active" } },
  }));
  await save.click();
  await expect(page.getByText(/请先在设备配置中停用该 SIP 分机/)).toBeVisible();
});
