import type { DashboardCellularLink, DashboardDevice, DeviceConfig } from "../types";
import type { DeviceDetail } from "../components/devices/types";

// Device and host readings arrive at different times. After a USB reconnect,
// the old interface name can already belong to a different modem.
export function cellularLinkForDevice(device: DashboardDevice, links?: DashboardCellularLink[]) {
  const { cellularDeviceId, cellularInterface } = device;
  if (!cellularDeviceId || !cellularInterface) return undefined;
  return links?.find((link) => link.interface === cellularInterface && link.deviceIds.includes(cellularDeviceId));
}

// The editable form can stay open across several discovery cycles. Do not
// replay its cached, read-only Linux paths when changing e.g. a display name.
export function configForSave(config: DeviceConfig, live: DeviceDetail) {
  if (config.deviceType !== "pcie_ec20_ec25") return config;
  const { interface: _iface, usbPath, atPort, controlDevice, ...editable } = config;
  if (live.id !== config.id || !live.physicalPresent ||
      !config.modemImei || config.modemImei !== live.modem?.imei) return editable;
  return {
    ...editable,
    interface: live.interface,
    usbPath: live.usbPath,
    atPort: live.atPort,
    controlDevice: live.controlDevice,
  };
}
