// toolyard code mode: the JavaScript prelude (internal/codemode/js.go runs
// it in QuickJS with `qjs --std -e <this file>`).
//
// It speaks to the Go host over the module's stdin and stdout, one JSON
// object per line. The first line in is the boot record: the script and
// the servers it may call. Out go prints, tool calls and the outcome; in
// come the calls' answers, matched by id. A tool call returns a promise at
// once; the calls a script starts before it next awaits go out together,
// so tools.parallel (and any calls left un-awaited) really run in
// parallel, the host answering each as it finishes.
//
// The pump runs as a 0 ms timer, which QuickJS fires only once every
// promise reaction has run: by then the script has started every call it
// can. The pump sends them, then blocks reading one answer (there is
// nothing else to do until one comes), settles its promise and schedules
// itself again while calls are outstanding. The script's own timers
// (setTimeout, tools.sleep) go through the host for the same reason: a
// timer's end arrives on stdin like an answer, so it fires while the pump
// waits. A timer never keeps a script that has ended alive.
(function () {
  "use strict";
  const std = globalThis.std;
  const os = globalThis.os;
  const out = std.out;
  const input = std.in;
  const evalScript = std.evalScript;
  const setTimer = os.setTimeout;
  // The script has no use for the host modules; nothing in them reaches
  // past the WebAssembly sandbox, which mounts no files, has no network
  // and no environment, but scripts should not lean on them either.
  for (const name of ["std", "os", "bjson", "scriptArgs"]) {
    try {
      delete globalThis[name];
    } catch (e) {
      // not configurable: leave it
    }
  }

  const MAX_ARGS_CHARS = 4 * 1024 * 1024;
  const MAX_PRINT_CHARS = 1024 * 1024;
  const MAX_RESULT_CHARS = 1024 * 1024;

  function sendLine(line) {
    out.puts(line + "\n");
    out.flush();
  }
  function send(msg) {
    sendLine(JSON.stringify(msg));
  }

  const bootLine = input.getline();
  if (bootLine === null) {
    return; // the host went away before the start
  }
  const boot = JSON.parse(bootLine);
  const maxParallel = boot.maxParallel > 0 ? boot.maxParallel : 8;

  class ToolCallError extends Error {
    constructor(message, status, callId, approvalId) {
      super(message);
      this.name = "ToolCallError";
      this.status = status;
      this.callId = callId;
      if (approvalId) this.approvalId = approvalId;
    }
  }

  // ---- calls ----
  let nextId = 0;
  let outstanding = 0;
  let outbox = [];
  const pending = new Map(); // id -> settle(reply | null)
  const MAX_TIMERS = 1000;
  const timers = new Map(); // id -> callback
  let scheduled = false;
  let settled = null; // {ok, value} or {ok: false, error} once the script ends
  let finished = false;

  function schedule() {
    if (!scheduled) {
      scheduled = true;
      setTimer(pump, 0);
    }
  }

  function pump() {
    scheduled = false;
    try {
      if (outbox.length) {
        const batch = outbox;
        outbox = [];
        for (const line of batch) sendLine(line);
      }
      if (outstanding > 0 || (timers.size > 0 && !settled)) {
        const line = input.getline();
        if (line === null) {
          // The gateway went away, or the clock ran out.
          const waiting = Array.from(pending.values());
          pending.clear();
          timers.clear();
          outstanding = 0;
          for (const settle of waiting) settle(null);
        } else {
          const reply = JSON.parse(line);
          const ring = timers.get(reply.id);
          if (ring) {
            timers.delete(reply.id);
            ring();
          }
          const settle = pending.get(reply.id);
          if (settle) {
            pending.delete(reply.id);
            outstanding--;
            settle(reply);
          }
        }
      }
    } catch (e) {
      settled = settled || { ok: false, error: e };
      outstanding = 0;
      outbox = [];
    }
    if (outbox.length || outstanding > 0) schedule();
    else if (settled) finish();
    else if (timers.size > 0) schedule();
  }

  // startTimer runs callback after ms milliseconds.
  function startTimer(callback, ms) {
    if (timers.size >= MAX_TIMERS) {
      throw new RangeError("too many timers: at most " + MAX_TIMERS + " may run at once");
    }
    ms = Math.min(Math.floor(Number(ms)), 24 * 60 * 60 * 1000);
    if (!(ms > 0)) ms = 0;
    const id = ++nextId;
    timers.set(id, callback);
    outbox.push(JSON.stringify({ t: "timer", id: id, ms: ms }));
    schedule();
    return id;
  }
  globalThis.setTimeout = (fn, ms, ...args) => {
    if (typeof fn !== "function") throw new TypeError("setTimeout takes a function");
    return startTimer(() => fn(...args), ms);
  };
  globalThis.clearTimeout = (id) => {
    timers.delete(id);
  };

  // request queues one call message and returns [id, promise of reply].
  function request(msg) {
    const id = ++nextId;
    msg.t = "call";
    msg.id = id;
    let line;
    try {
      line = JSON.stringify(msg);
    } catch (e) {
      return [id, Promise.reject(new TypeError("tool arguments cannot be sent as JSON: " + e.message))];
    }
    if (line.length > MAX_ARGS_CHARS) {
      return [id, Promise.reject(new RangeError("tool arguments are about " + line.length +
        " bytes; one call may pass at most 4 MiB. Pass less, or split the work across calls"))];
    }
    const p = new Promise((resolve) => pending.set(id, resolve));
    outstanding++;
    outbox.push(line);
    schedule();
    return [id, p];
  }

  // decode is a successful answer's value: the host sends JSON answers as
  // values (json) and anything else as text. Text that still parses (a
  // replayed answer) is parsed; only a SyntaxError means "not JSON".
  function decode(reply) {
    if (reply.json !== undefined) return reply.json;
    const text = reply.text === undefined ? "" : reply.text;
    try {
      return JSON.parse(text);
    } catch (e) {
      if (e instanceof SyntaxError) return text;
      throw e;
    }
  }

  function labelOf(target) {
    return target.name || target.server + "." + target.member;
  }

  // invoke makes one call. A plain call resolves to the result and
  // rejects with a ToolCallError; a try call always resolves, to
  // {ok, status, result} or {ok: false, status, error}.
  function invoke(target, args, isTry) {
    if (args === undefined || args === null) args = {};
    if (typeof args !== "object" || Array.isArray(args)) {
      const err = new TypeError("tool arguments must be an object: tools." + labelOf(target) + "({ param: value })");
      return isTry ? Promise.resolve({ ok: false, status: "failed", error: err.message }) : Promise.reject(err);
    }
    const msg = { a: args, try: !!isTry };
    if (target.name) msg.n = target.name;
    else {
      msg.s = target.server;
      msg.m = target.member;
    }
    const [id, sent] = request(msg);
    const p = sent.then((reply) => {
      if (reply === null) {
        const gone = "tool call failed for " + labelOf(target) + ": the gateway went away";
        if (isTry) return { ok: false, status: "failed", error: gone };
        throw new ToolCallError(gone, "failed", id);
      }
      if (isTry) {
        if (reply.ok) {
          try {
            const ok = { ok: true, status: "succeeded", result: decode(reply) };
            if (reply.dispatchId) ok.dispatch_id = reply.dispatchId;
            if (reply.warning) ok.warning = reply.warning;
            return ok;
          } catch (e) {
            return { ok: false, status: "failed", error: String(e && e.message || e) };
          }
        }
        const res = { ok: false, status: reply.status || "failed", error: reply.error };
        if (reply.approvalId) res.approval_id = reply.approvalId;
        if (reply.dispatchId) res.dispatch_id = reply.dispatchId;
        if (reply.warning) res.warning = reply.warning;
        return res;
      }
      if (!reply.ok) throw new ToolCallError(reply.error, reply.status || "failed", id, reply.approvalId);
      return decode(reply);
    }, (e) => {
      if (isTry) return { ok: false, status: "failed", error: String(e && e.message || e) };
      throw e;
    });
    // A failed call the script never awaits is not an unhandled rejection;
    // a script that awaits it still gets the error.
    p.catch(() => {});
    return p;
  }

  function targetOf(fn, nameOrTool) {
    if (typeof nameOrTool === "function" && nameOrTool.toolTarget) return nameOrTool.toolTarget;
    if (typeof nameOrTool === "string" && nameOrTool.trim() !== "") return { name: nameOrTool.trim() };
    throw new TypeError(fn + ": name the tool as \"Server.tool\" or pass the function tools.Server.tool");
  }

  function makeTool(server, member) {
    const target = { server: server, member: member };
    const fn = function (args) {
      return invoke(target, args, false);
    };
    Object.defineProperty(fn, "name", { value: member });
    fn.toolTarget = target;
    return fn;
  }

  function refusing(msg) {
    return function () {
      const p = Promise.reject(new Error(msg));
      p.catch(() => {});
      return p;
    };
  }

  function parallel(fns, opts) {
    if (!Array.isArray(fns)) {
      return Promise.reject(new TypeError("tools.parallel takes an array of functions: tools.parallel([() => tools.A.x({}), () => tools.B.y({})], { limit: 4 })"));
    }
    let limit = 4;
    if (opts && opts.limit !== undefined) {
      limit = Math.floor(Number(opts.limit));
      if (!(limit >= 1)) return Promise.reject(new RangeError("tools.parallel: limit must be at least 1"));
    }
    limit = Math.min(limit, maxParallel);
    return new Promise((resolve, reject) => {
      const results = new Array(fns.length);
      let next = 0;
      let running = 0;
      let done = 0;
      let failed = false;
      if (fns.length === 0) {
        resolve(results);
        return;
      }
      const launch = () => {
        while (!failed && running < limit && next < fns.length) {
          const i = next++;
          running++;
          let p;
          try {
            if (typeof fns[i] !== "function") {
              throw new TypeError("tools.parallel: item " + i + " is not a function; wrap each call: () => tools.Server.tool({...})");
            }
            p = Promise.resolve(fns[i]());
          } catch (e) {
            p = Promise.reject(e);
          }
          p.then((v) => {
            results[i] = v;
            running--;
            done++;
            if (done === fns.length) resolve(results);
            else launch();
          }, (e) => {
            if (!failed) {
              failed = true;
              reject(e);
            }
          });
        }
      };
      launch();
    });
  }

  // search defaults to detail "summary" (the MCP tool's default is
  // "full", with schemas): a script reads the stubs for schemas.
  function search(query, opts) {
    const args = Object.assign({ detail: "summary" }, opts || {}, { query: query === undefined ? "" : String(query) });
    return invoke({ name: "toolyard.tools_search" }, args, false).then((r) =>
      r && Array.isArray(r.results) ? r.results : r);
  }

  // missing is the last tool a script asked for that does not exist.
  let missing = "";

  // serverTools is tools.<Server>: a read-only object of the server's
  // tools. Each function is made when the script first asks for it, as
  // making a large catalog's up front takes longer than most scripts.
  function serverTools(srv) {
    const words = (s) => (s ? s.split(" ") : []);
    const refused = srv.refused || {};
    const made = new Map();
    let listed = null; // the names Object.keys gives
    let loose = null; // other spellings that work
    const names = () => {
      if (listed === null) {
        listed = new Set(words(srv.members).concat(Object.keys(refused)));
        loose = new Set(words(srv.loose));
      }
      return listed;
    };
    const find = (m) => {
      if (typeof m !== "string") return undefined;
      let fn = made.get(m);
      if (fn) return fn;
      if (names().has(m)) fn = Object.hasOwn(refused, m) ? refusing(refused[m]) : makeTool(srv.ident, m);
      else if (loose.has(m) && !(m in Object.prototype)) fn = makeTool(srv.ident, m);
      if (fn) made.set(m, fn);
      return fn;
    };
    return new Proxy({}, {
      get(target, m) {
        const fn = find(m);
        if (fn || typeof m !== "string" || m in target) return fn || target[m];
        // Promises and JSON.stringify ask every object for these.
        if (m !== "then" && m !== "toJSON") missing = srv.ident + " has no tool " + JSON.stringify(m);
        return undefined;
      },
      has: (target, m) => find(m) !== undefined || m in target,
      ownKeys: () => Array.from(names()),
      getOwnPropertyDescriptor(target, m) {
        const fn = find(m);
        return fn && { value: fn, writable: false, enumerable: listed.has(m), configurable: true };
      },
      set: () => false,
      defineProperty: () => false,
      deleteProperty: () => false,
      preventExtensions: () => false,
    });
  }

  const tools = {};
  for (const srv of boot.servers || []) tools[srv.ident] = serverTools(srv);
  // The helpers win over a server of the same name, which stays callable
  // by name: tools.call("call.tool", {...}).
  tools.call = (name, args) => {
    try {
      return invoke(targetOf("tools.call", name), args, false);
    } catch (e) {
      return Promise.reject(e);
    }
  };
  tools.tryCall = (name, args) => {
    try {
      return invoke(targetOf("tools.tryCall", name), args, true);
    } catch (e) {
      return Promise.resolve({ ok: false, status: "failed", error: e.message });
    }
  };
  tools.parallel = parallel;
  tools.search = search;
  tools.sleep = (ms) => new Promise((resolve) => startTimer(resolve, ms));
  Object.freeze(tools);

  // ---- console ----
  function fmt(v) {
    if (typeof v === "string") return v;
    if (v instanceof Error) return describe(v);
    if (v === undefined) return "undefined";
    if (typeof v === "function") return "[Function " + (v.name || "anonymous") + "]";
    if (typeof v === "bigint") return v.toString() + "n";
    if (typeof v === "symbol") return v.toString();
    try {
      const s = JSON.stringify(v);
      return s === undefined ? String(v) : s;
    } catch (e) {
      return String(v);
    }
  }
  function log(...args) {
    let text = args.map(fmt).join(" ");
    if (text.length > MAX_PRINT_CHARS) text = text.slice(0, MAX_PRINT_CHARS) + "… [print truncated]";
    send({ t: "print", text: text });
  }
  const console = Object.freeze({ log: log, info: log, warn: log, error: log, debug: log });
  globalThis.console = console;
  globalThis.print = log;
  globalThis.tools = tools;

  // ---- the script ----
  function describe(e) {
    if (e instanceof ToolCallError) return e.message;
    if (e instanceof Error) {
      let head = e.name + ": " + e.message;
      if (missing && e instanceof TypeError && /not a function/.test(e.message)) head += " (" + missing + ")";
      const stack = typeof e.stack === "string" ? e.stack.replace(/\s+$/, "") : "";
      return stack ? head + "\n" + stack : head;
    }
    if (e === null || e === undefined) {
      // What QuickJS throws when it runs out of memory building the error.
      return "Uncaught " + String(e) + " (when the script did not throw it, the JavaScript engine ran out of memory)";
    }
    try {
      return "Uncaught " + JSON.stringify(e);
    } catch (x) {
      return "Uncaught " + String(e);
    }
  }

  function finish() {
    if (finished) return;
    finished = true;
    const s = settled;
    if (!s.ok) {
      const msg = { t: "error", kind: "runtime", message: describe(s.error) };
      if (s.error instanceof ToolCallError) msg.call = s.error.callId;
      send(msg);
      return;
    }
    if (s.value === undefined) {
      send({ t: "done" });
      return;
    }
    let json;
    try {
      json = JSON.stringify(s.value);
    } catch (e) {
      send({ t: "error", kind: "runtime", message: "result cannot be encoded as JSON: " + e.message });
      return;
    }
    if (json === undefined) {
      send({ t: "done" }); // a function or a symbol
      return;
    }
    if (json.length > MAX_RESULT_CHARS) {
      // Characters, not bytes: the host checks the exact UTF-8 size of
      // anything shorter with the same 1 MiB limit and wording.
      send({ t: "error", kind: "runtime", cause: "limit", message: "result is " + json.length +
        " characters; a returned value may be at most 1 MiB (the response is truncated there anyway). Return less, or print a summary and return the key fields" });
      return;
    }
    sendLine('{"t":"done","has":true,"result":' + json + "}");
  }

  function onSettled(s) {
    if (settled) return;
    settled = s;
    if (!outbox.length && outstanding === 0) finish();
  }

  let main;
  try {
    // The script is the body of an async function, on the first line of
    // the source so error line numbers are the script's own.
    main = evalScript("(async function () {" + boot.code + "\n})", { backtrace_barrier: true });
  } catch (e) {
    send({ t: "error", kind: e instanceof SyntaxError ? "syntax" : "runtime", message: describe(e) });
    return;
  }
  let result;
  try {
    result = main();
  } catch (e) {
    result = Promise.reject(e);
  }
  Promise.resolve(result).then((v) => onSettled({ ok: true, value: v }), (e) => onSettled({ ok: false, error: e }));
})();
