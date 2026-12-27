import { instance } from "./credentialsTestUtils";

/** The controller and remote-host rows shared by the host-scope suites, with the listings built from them. */
export const CONTROLLER_ROW = instance({ name: "controller-only", providerId: "anthropic", authModes: ["apiKey"] });
export const HOST_ROW = instance({ name: "on-beta", providerId: "anthropic", authModes: ["apiKey"] });
export const CONTROLLER_LIST = { instances: [CONTROLLER_ROW], availableProviders: [] };
export const HOST_LIST = { instances: [HOST_ROW], availableProviders: [] };
