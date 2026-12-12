import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import ts from "typescript";

const source = await readFile(new URL("../src/lib/phoneCalls.ts", import.meta.url), "utf8");
const compiled = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.ES2022, target: ts.ScriptTarget.ES2022 },
});
const { findCall, mediaPhase, incomingCall } = await import(
  `data:text/javascript;base64,${Buffer.from(compiled.outputText).toString("base64")}`
);

const data = { mode: 1, index: 1, state: 0, direction: 0 };
const voice = { mode: 0, index: 2, state: 2, direction: 0, number: "10086" };
const feed = (...calls) => ({ transport: "cellular", calls: [data, ...calls] });
const own = { id: "2", transport: "cellular", number: "10086", incoming: false };

test("outgoing short numbers match a known country prefix without suffix matching", () => {
  for (const number of ["10000", "10086"]) {
    for (const prefix of ["", "+86", "0086"]) {
      const current = { ...voice, number: prefix + number };
      assert.equal(findCall(feed(current), { ...own, number, id: "" }), current);
    }
  }
  for (const number of ["10000", "+4310086", "9910086", "+86110086"]) {
    assert.equal(findCall(feed({ ...voice, number }), own), undefined);
  }
});

test("never bind a data row, reused index, incoming call, conference or second voice call", () => {
  assert.equal(findCall(feed(), own), undefined);
  for (const change of [{ direction: 1 }, { index: 8 }, { mode: 1 }, { multiparty: 1 }, { number: "10000" }]) {
    assert.equal(findCall(feed({ ...voice, ...change }), own), undefined);
  }
  assert.equal(findCall(feed(voice, { ...voice, index: 3 }), own), undefined);
});

test("only an identified outgoing call may receive early media", () => {
  for (const state of [2, 3]) {
    assert.equal(mediaPhase(own, { ...voice, state }), "early");
    assert.equal(mediaPhase(own, { ...voice, state, number: "" }), null);
  }
  assert.equal(mediaPhase(own, { ...voice, state: 0 }), "active");
  const incoming = { ...voice, direction: 1, state: 4 };
  assert.equal(incomingCall(feed(incoming)), incoming);
  assert.equal(mediaPhase({ ...own, incoming: true }, incoming), null);
  assert.equal(mediaPhase(own, { ...voice, state: 1 }), null);
  assert.equal(mediaPhase(own, data), null);
});
