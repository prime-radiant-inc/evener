import path from "node:path";
import { fileURLToPath } from "node:url";

const frontendDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

export const E2E_DEFAULT_PORT = 4183;
export const E2E_PORT = Number(process.env.EVENER_E2E_PORT || String(E2E_DEFAULT_PORT));
export const E2E_BASE_URL = `http://127.0.0.1:${E2E_PORT}`;
export const E2E_INFO_FILE_REL = "test-results/e2e-server.json";
export const E2E_INFO_FILE = path.join(frontendDir, E2E_INFO_FILE_REL);
