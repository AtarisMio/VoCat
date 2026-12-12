import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import ts from "typescript";

const source = await readFile(new URL("../src/lib/deviceBinding.ts", import.meta.url), "utf8");
const compiled = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.ES2022, target: ts.ScriptTarget.ES2022 },
});
const { cellularLinkForDevice, configForSave } = await import(
  `data:text/javascript;base64,${Buffer.from(compiled.outputText).toString("base64")}`
);

const editable = { id: "modem-A", name: "Edited", deviceType: "pcie_ec20_ec25", modemImei: "000000000000001" };
const oldPaths = { interface: "wwan0", usbPath: "1-8", atPort: "/dev/ttyUSB2", controlDevice: "/dev/cdc-wdm0" };
const paths = { interface: "wwan2", usbPath: "1-3.3", atPort: "/dev/ttyUSB10", controlDevice: "/dev/cdc-wdm2" };
const config = { ...editable, ...oldPaths };
const live = { id: editable.id, physicalPresent: true, modem: { imei: editable.modemImei }, ...paths };

test("saving a renamed EC20 uses only the currently matched paths", () => {
  assert.deepEqual(configForSave(config, live), { ...editable, ...paths });
  assert.equal(config.interface, "wwan0");
});

test("offline, missing IMEI or wrong identity never writes cached EC20 paths", () => {
  for (const change of [
    { physicalPresent: false }, { id: "modem-B" }, { modem: {} }, { modem: { imei: "000000000000002" } },
  ]) {
    assert.deepEqual(configForSave(config, { ...live, ...change }), editable);
  }
});

test("PC/SC and other non-EC20 configurations keep their own bindings", () => {
  for (const deviceType of ["usb_sim_reader", "ml307", "wifi_410"]) {
    const other = { ...config, deviceType };
    assert.deepEqual(configForSave(other, live), other);
  }
});

test("the dashboard never assigns counters by interface or device ID alone", () => {
  const device = { cellularDeviceId: "physical-A", cellularInterface: "wwan2" };
  const stale = [
    { interface: "wwan0", deviceIds: ["physical-A"], rxBytes: 500 },
    { interface: "wwan2", deviceIds: ["physical-B"], rxBytes: 300 },
  ];
  assert.equal(cellularLinkForDevice(device, stale), undefined);
  const current = { interface: "wwan2", deviceIds: ["physical-A"], rxBytes: 42 };
  assert.equal(cellularLinkForDevice(device, [...stale, current]), current);
  assert.equal(cellularLinkForDevice({ ...device, cellularInterface: "" }, [current]), undefined);
});
