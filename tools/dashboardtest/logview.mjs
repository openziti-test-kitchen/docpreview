// Loads the page at `#preview=<id>&view=logs` and checks the log view: the page is that one log,
// and "Full dashboard" puts the rest back.
//
// The pull request comment links its status word there, so a reviewer lands on the build log and
// nothing else. Run it once more with LOGVIEW_PLAIN=1 to check that a plain `#preview=<id>` still
// opens the full dashboard, that its Maximize button and Esc enter and leave the log view, and that
// its pop-out button opens the log view in a new window.
//
// # Running it
//
//   npm install --prefix tools/dashboardtest
//   cd tools/dashboardtest && node logview.mjs && LOGVIEW_PLAIN=1 node logview.mjs
import {readFileSync} from "node:fs";
import {dirname, join} from "node:path";
import {fileURLToPath} from "node:url";
import {JSDOM, VirtualConsole} from "jsdom";

const here = dirname(fileURLToPath(import.meta.url));
const dashboard = process.env.NFPREVIEW_DASHBOARD ||
  join(here, "..", "..", "internal", "daemon", "dashboard.html");

let failures = 0;
const fail = msg => { failures++; console.log(`   FAIL: ${msg}`); };
const ok = msg => console.log(`   ok: ${msg}`);

const PREVIEW = "e13c067994e2";
const PROJECT = "acme/docs";
const BUILD = "20260810-140000-a4fd6c9";

const streams = [];

// A build in flight: the row is building and the build list already carries the row the daemon
// wrote before starting, which is what the pane tails.
function statusPayload() {
  return {
    exposer: "test", instance: "harness-1", version: "v9.9.9 · abcdef123456",
    can_rebuild: true, pending: 0, running: 1,
    previews: [{
      preview_id: PREVIEW, repo: `github:${PROJECT}`, number: 146, branch: "feature/roles",
      name: "a-acme-docs-feature-roles", url: "", state: "building",
      updated_at: "2026-08-10T14:00:00.000Z", commit: "a4fd6c9",
      pr_url: "https://example.invalid/pr/146",
    }],
    events: [{
      repo: `github:${PROJECT}`, preview_id: PREVIEW, number: 146, branch: "feature/roles",
      at: "2026-08-10T14:00:00.000Z", kind: "building", commit: "a4fd6c9",
      message: "building", openable: false,
    }],
  };
}

const vc = new VirtualConsole();
vc.on("jsdomError", e => fail(`page threw: ${e.message}`));
vc.on("error", (...a) => fail(`console.error: ${a.map(String).join(" ")}`));

const dom = new JSDOM(readFileSync(dashboard, "utf8"), {
  runScripts: "dangerously",
  // The whole point of the file: the page is entered at the fragment, the way a link from a pull
  // request enters it.
  url: `http://127.0.0.1:8471/#preview=${PREVIEW}${process.env.LOGVIEW_PLAIN ? "" : "&view=logs"}`,
  virtualConsole: vc,
  beforeParse(win) {
    // A live build: a start, a line, and no done. The stream stays open, which is what makes the
    // link worth following while the build runs.
    win.EventSource = class {
      constructor(url) {
        this.url = url;
        this.readyState = 1;
        this.listeners = {};
        if (!/^\/logs\/.+\/stream/.test(url)) return;
        streams.push(this);
        setTimeout(() => {
          if (this.readyState !== 1) return;
          this.emit("start", JSON.stringify({build_id: BUILD, live: true}));
          this.emit("line", JSON.stringify({text: "$ npm ci --no-audit --no-fund"}));
        }, 10);
      }
      emit(type, data) { for (const fn of this.listeners[type] || []) fn({data}); }
      addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
      close() { this.readyState = 2; }
    };
    win.fetch = async url => {
      const body =
        url === "/status" ? statusPayload() :
        url === `/logs/${PREVIEW}` ? {
          preview_id: PREVIEW, live: true, logs: [{
            preview_id: PREVIEW, build_id: BUILD, size: 512, state: "building",
            seconds: 0, mod_time: "2026-08-10T14:00:05.000Z",
            started_at: "2026-08-10T14:00:00.000Z", commit: "a4fd6c9",
          }],
        } :
        url === "/api/admin" ? {secrets: true, projects: true} : {};
      return {ok: true, status: 200, statusText: "OK",
        json: async () => body, text: async () => JSON.stringify(body)};
    };
    win.matchMedia = () => ({matches: false, addEventListener() {}});
    win.HTMLElement.prototype.scrollIntoView = function () {};
    win.scrollTo = () => {};
    win.CSS = {escape: s => String(s).replace(/[^\w-]/g, ch => "\\" + ch)};
    win.requestAnimationFrame = fn => setTimeout(fn, 0);
    win.getSelection = () => ({isCollapsed: true});
  },
});

const win = dom.window;
await new Promise(r => win.addEventListener("load", r));
await new Promise(r => setTimeout(r, 400));

if (!win.eval("ui")) {
  console.log("FATAL: the page's ui object is unreachable; its script did not run");
  process.exit(1);
}

// The first status, delivered the way the live page gets it: over the event stream rather than a
// fetch, which is why this is driven rather than waited for. The fragment cannot be acted on before
// it arrives: the preview it names has to exist on the page first.
win.eval(`applyStatus(${JSON.stringify(statusPayload())})`);
await new Promise(r => setTimeout(r, 400));

const plain = !!process.env.LOGVIEW_PLAIN;
const body = win.document.body;
console.log(`the page was entered at #preview=${PREVIEW}${plain ? "" : "&view=logs"}`);

if (!win.document.querySelector(".item.open")) {
  fail("no row is open: the fragment was ignored");
} else {
  ok("the row named in the fragment is open");
}

if (plain) {
  if (body.classList.contains("logview")) fail("a plain #preview link opened the log view");
  else ok("a plain #preview link opens the full dashboard");
  const max = win.document.querySelector('.item.open [data-role="max"]');
  if (!max) {
    fail("the open row has no Maximize button");
  } else {
    max.click();
    if (!body.classList.contains("logview")) fail("Maximize did not enter the log view");
    else ok("Maximize enters the log view");
    if (win.location.hash !== `#preview=${PREVIEW}&view=logs`) {
      fail(`after Maximize the address is ${win.location.hash}, want #preview=${PREVIEW}&view=logs`);
    } else {
      ok("Maximize writes the log view address");
    }
    win.document.dispatchEvent(new win.KeyboardEvent("keydown", {key: "Escape", bubbles: true}));
    if (body.classList.contains("logview")) fail("Esc did not leave the log view");
    else ok("Esc leaves the log view");
  }
  const pop = win.document.querySelector('.item.open [data-role="popout"]');
  if (!pop) {
    fail("the open row has no pop-out button");
  } else {
    const opened = [];
    win.open = (url, name, features) => { opened.push({url, name, features}); return null; };
    pop.click();
    const want = `/#preview=${PREVIEW}&view=logs`;
    if (opened.length !== 1) fail(`pop-out opened ${opened.length} window(s), want 1`);
    else if (opened[0].url !== want) fail(`pop-out opened ${opened[0].url}, want ${want}`);
    else ok("pop-out opens the log view in its own window");
    if (body.classList.contains("logview")) fail("pop-out put this page in the log view");
    else ok("pop-out leaves this page as it was");
  }
} else if (!body.classList.contains("logview")) {
  fail("the page is not in the log view");
} else {
  ok("the page is in the log view");
  const exit = win.document.getElementById("logview-exit");
  if (!exit) {
    fail("there is no way back to the full dashboard");
  } else {
    exit.click();
    if (body.classList.contains("logview")) fail("Full dashboard left the page in the log view");
    else ok("Full dashboard leaves the log view");
    if (win.location.hash !== `#preview=${PREVIEW}`) {
      fail(`the address is ${win.location.hash}, want #preview=${PREVIEW} so a reload stays on the row`);
    } else {
      ok("the address keeps the preview and drops view=logs");
    }
    if (!win.document.querySelector(".item.open")) fail("leaving the log view closed the row");
    else ok("the row stays open on the full dashboard");
  }
}

console.log("");
console.log(`${failures} failure(s)`);
process.exit(failures ? 1 : 0);
