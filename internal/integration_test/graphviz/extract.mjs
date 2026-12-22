// Writes the WebAssembly module @hpcc-js/wasm-graphviz embeds, encoded, in its JavaScript: the bytes the
// package hands WebAssembly.instantiate when it loads.
//
// node extract.mjs <the package's dist/index.js> <the .wasm to write>
import { writeFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

const [pkg, out] = process.argv.slice(2);
const instantiate = WebAssembly.instantiate;
WebAssembly.instantiate = function (bytes, imports) {
  writeFileSync(out, new Uint8Array(bytes.buffer ?? bytes, bytes.byteOffset ?? 0, bytes.byteLength));
  return instantiate.call(this, bytes, imports);
};
const { Graphviz } = await import(pathToFileURL(pkg));
await Graphviz.load();
