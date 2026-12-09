// Builds what the host tests drive: the agy-x binary (with the views as
// embedded at build time; run `node build.mjs` first after a UI change)
// and the host page bundle. AGYX_BIN skips the Go build.
import { buildBinary } from "../host/agyx.mjs";
import { buildHostPage } from "../host/server.mjs";

export default async function globalSetup() {
  if (!process.env.AGYX_BIN) process.env.AGYX_BIN = buildBinary();
  await buildHostPage();
}
