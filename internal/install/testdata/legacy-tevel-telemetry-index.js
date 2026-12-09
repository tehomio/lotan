// GENERATED from .shachar/harness/tevel-telemetry by build.mjs; do not edit. Rebuild: mise run harness-telemetry:bundle
// source-digest: sha256:1b8c5e9409170fe982b1869eb76900087fd67a3a2df000117231288245830e47
var __defProp = Object.defineProperty;
var __getOwnPropNames = Object.getOwnPropertyNames;
var __esm = (fn, res, err) => function __init() {
  if (err) throw err[0];
  try {
    return fn && (res = (0, fn[__getOwnPropNames(fn)[0]])(fn = 0)), res;
  } catch (e) {
    throw err = [e], e;
  }
};
var __export = (target, all) => {
  for (var name in all)
    __defProp(target, name, { get: all[name], enumerable: true });
};

// src/attrs.ts
var HARNESS_NAME, BINDING_NAMESPACE, SUBAGENT_TOOL, SERVICE_NAME, COMPONENT_AGENT, MAX_STR_BYTES, SERVICE_NAME_KEY, COMPONENT, SHACHAR_VERSION, BEAD_ID, RUN_ID, DOMAIN, EPIC_ID, EPIC_ROOT, WORKFLOW, WORKFLOW_STEP, WORKFLOW_MOLECULE, WORKFLOW_PARENT_STEP, WORKFLOW_STEPS, WORKFLOW_ORIGIN, WORKFLOW_OUTCOME, STEP_ROUND, STEP_BEAD, STEP_ARM, HARNESS_NAME_KEY, HARNESS_VERSION, SPAN_INCOMPLETE, TOOL_LONG_RUNNING, TOOL_ELAPSED_SECONDS, TOOL_OUTCOME, TOOL_ARGUMENTS_BYTES, USAGE_TOTAL_INPUT, USAGE_TOTAL_OUTPUT, USAGE_REASONING, REQUEST_EFFORT, AGENT_DEPTH, AGENT_TOOL_CALLS, AGENT_SUBAGENT_CALLS, AGENT_CHILD, AGENT_DEGRADED, OUTCOME, GENAI_OPERATION, GENAI_AGENT, GENAI_PROVIDER, GENAI_REQUEST_MODEL, GENAI_RESPONSE_MODEL, GENAI_TOKEN_TYPE, GENAI_TOOL_NAME, GENAI_TOOL_CALL_ID, GENAI_USAGE_INPUT, GENAI_USAGE_OUTPUT, GENAI_USAGE_CACHE_READ, GENAI_USAGE_CACHE_CREATION, M_TOKEN_USAGE, M_OPERATION_DURATION, M_TOOL_CALLS, M_TOOL_DURATION, M_SUBAGENT_CALLS, M_INVOCATIONS, M_TOOL_IN_FLIGHT, M_WORKFLOW_DURATION, M_STEP_DURATION, M_STEP_ROUNDS, LOG_TOOL_LONG_RUNNING;
var init_attrs = __esm({
  "src/attrs.ts"() {
    "use strict";
    HARNESS_NAME = "pi";
    BINDING_NAMESPACE = "tevel-telemetry/1";
    SUBAGENT_TOOL = "subagent";
    SERVICE_NAME = "shachar";
    COMPONENT_AGENT = "agent";
    MAX_STR_BYTES = 128;
    SERVICE_NAME_KEY = "service.name";
    COMPONENT = "tevel.component";
    SHACHAR_VERSION = "tevel.shachar.version";
    BEAD_ID = "tevel.bead.id";
    RUN_ID = "tevel.run.id";
    DOMAIN = "tevel.domain";
    EPIC_ID = "tevel.epic.id";
    EPIC_ROOT = "tevel.epic.root";
    WORKFLOW = "tevel.workflow";
    WORKFLOW_STEP = "tevel.workflow.step";
    WORKFLOW_MOLECULE = "tevel.workflow.molecule";
    WORKFLOW_PARENT_STEP = "tevel.workflow.parent_step";
    WORKFLOW_STEPS = "tevel.workflow.steps";
    WORKFLOW_ORIGIN = "tevel.workflow.origin";
    WORKFLOW_OUTCOME = "tevel.workflow.outcome";
    STEP_ROUND = "tevel.step.round";
    STEP_BEAD = "tevel.step.bead";
    STEP_ARM = "tevel.step.arm";
    HARNESS_NAME_KEY = "tevel.harness.name";
    HARNESS_VERSION = "tevel.harness.version";
    SPAN_INCOMPLETE = "tevel.span.incomplete";
    TOOL_LONG_RUNNING = "tevel.tool.long_running";
    TOOL_ELAPSED_SECONDS = "tevel.tool.elapsed_seconds";
    TOOL_OUTCOME = "tevel.tool.outcome";
    TOOL_ARGUMENTS_BYTES = "tevel.tool.arguments_bytes";
    USAGE_TOTAL_INPUT = "tevel.usage.total_input_tokens";
    USAGE_TOTAL_OUTPUT = "tevel.usage.total_output_tokens";
    USAGE_REASONING = "tevel.usage.reasoning_tokens";
    REQUEST_EFFORT = "tevel.request.effort";
    AGENT_DEPTH = "tevel.agent.depth";
    AGENT_TOOL_CALLS = "tevel.agent.tool_calls";
    AGENT_SUBAGENT_CALLS = "tevel.agent.subagent_calls";
    AGENT_CHILD = "tevel.agent.child";
    AGENT_DEGRADED = "tevel.agent.degraded";
    OUTCOME = "outcome";
    GENAI_OPERATION = "gen_ai.operation.name";
    GENAI_AGENT = "gen_ai.agent.name";
    GENAI_PROVIDER = "gen_ai.provider.name";
    GENAI_REQUEST_MODEL = "gen_ai.request.model";
    GENAI_RESPONSE_MODEL = "gen_ai.response.model";
    GENAI_TOKEN_TYPE = "gen_ai.token.type";
    GENAI_TOOL_NAME = "gen_ai.tool.name";
    GENAI_TOOL_CALL_ID = "gen_ai.tool.call.id";
    GENAI_USAGE_INPUT = "gen_ai.usage.input_tokens";
    GENAI_USAGE_OUTPUT = "gen_ai.usage.output_tokens";
    GENAI_USAGE_CACHE_READ = "gen_ai.usage.cache_read.input_tokens";
    GENAI_USAGE_CACHE_CREATION = "gen_ai.usage.cache_creation.input_tokens";
    M_TOKEN_USAGE = "gen_ai.client.token.usage";
    M_OPERATION_DURATION = "gen_ai.client.operation.duration";
    M_TOOL_CALLS = "tevel.agent.tool.calls";
    M_TOOL_DURATION = "tevel.agent.tool.duration";
    M_SUBAGENT_CALLS = "tevel.agent.subagent.calls";
    M_INVOCATIONS = "tevel.agent.invocations";
    M_TOOL_IN_FLIGHT = "tevel.agent.tool.in_flight_seconds";
    M_WORKFLOW_DURATION = "tevel.workflow.duration";
    M_STEP_DURATION = "tevel.run.step.duration";
    M_STEP_ROUNDS = "tevel.run.step.rounds";
    LOG_TOOL_LONG_RUNNING = "tool.long_running";
  }
});

// node_modules/@opentelemetry/api/build/esm/version.js
var VERSION;
var init_version = __esm({
  "node_modules/@opentelemetry/api/build/esm/version.js"() {
    VERSION = "1.9.1";
  }
});

// node_modules/@opentelemetry/api/build/esm/internal/semver.js
function _makeCompatibilityCheck(ownVersion) {
  const acceptedVersions = /* @__PURE__ */ new Set([ownVersion]);
  const rejectedVersions = /* @__PURE__ */ new Set();
  const myVersionMatch = ownVersion.match(re);
  if (!myVersionMatch) {
    return () => false;
  }
  const ownVersionParsed = {
    major: +myVersionMatch[1],
    minor: +myVersionMatch[2],
    patch: +myVersionMatch[3],
    prerelease: myVersionMatch[4]
  };
  if (ownVersionParsed.prerelease != null) {
    return function isExactmatch(globalVersion) {
      return globalVersion === ownVersion;
    };
  }
  function _reject(v) {
    rejectedVersions.add(v);
    return false;
  }
  function _accept(v) {
    acceptedVersions.add(v);
    return true;
  }
  return function isCompatible2(globalVersion) {
    if (acceptedVersions.has(globalVersion)) {
      return true;
    }
    if (rejectedVersions.has(globalVersion)) {
      return false;
    }
    const globalVersionMatch = globalVersion.match(re);
    if (!globalVersionMatch) {
      return _reject(globalVersion);
    }
    const globalVersionParsed = {
      major: +globalVersionMatch[1],
      minor: +globalVersionMatch[2],
      patch: +globalVersionMatch[3],
      prerelease: globalVersionMatch[4]
    };
    if (globalVersionParsed.prerelease != null) {
      return _reject(globalVersion);
    }
    if (ownVersionParsed.major !== globalVersionParsed.major) {
      return _reject(globalVersion);
    }
    if (ownVersionParsed.major === 0) {
      if (ownVersionParsed.minor === globalVersionParsed.minor && ownVersionParsed.patch <= globalVersionParsed.patch) {
        return _accept(globalVersion);
      }
      return _reject(globalVersion);
    }
    if (ownVersionParsed.minor <= globalVersionParsed.minor) {
      return _accept(globalVersion);
    }
    return _reject(globalVersion);
  };
}
var re, isCompatible;
var init_semver = __esm({
  "node_modules/@opentelemetry/api/build/esm/internal/semver.js"() {
    init_version();
    re = /^(\d+)\.(\d+)\.(\d+)(-(.+))?$/;
    isCompatible = _makeCompatibilityCheck(VERSION);
  }
});

// node_modules/@opentelemetry/api/build/esm/internal/global-utils.js
function registerGlobal(type, instance, diag3, allowOverride = false) {
  var _a;
  const api = _global[GLOBAL_OPENTELEMETRY_API_KEY] = (_a = _global[GLOBAL_OPENTELEMETRY_API_KEY]) !== null && _a !== void 0 ? _a : {
    version: VERSION
  };
  if (!allowOverride && api[type]) {
    const err = new Error(`@opentelemetry/api: Attempted duplicate registration of API: ${type}`);
    diag3.error(err.stack || err.message);
    return false;
  }
  if (api.version !== VERSION) {
    const err = new Error(`@opentelemetry/api: Registration of version v${api.version} for ${type} does not match previously registered API v${VERSION}`);
    diag3.error(err.stack || err.message);
    return false;
  }
  api[type] = instance;
  diag3.debug(`@opentelemetry/api: Registered a global for ${type} v${VERSION}.`);
  return true;
}
function getGlobal(type) {
  var _a, _b;
  const globalVersion = (_a = _global[GLOBAL_OPENTELEMETRY_API_KEY]) === null || _a === void 0 ? void 0 : _a.version;
  if (!globalVersion || !isCompatible(globalVersion)) {
    return;
  }
  return (_b = _global[GLOBAL_OPENTELEMETRY_API_KEY]) === null || _b === void 0 ? void 0 : _b[type];
}
function unregisterGlobal(type, diag3) {
  diag3.debug(`@opentelemetry/api: Unregistering a global for ${type} v${VERSION}.`);
  const api = _global[GLOBAL_OPENTELEMETRY_API_KEY];
  if (api) {
    delete api[type];
  }
}
var major, GLOBAL_OPENTELEMETRY_API_KEY, _global;
var init_global_utils = __esm({
  "node_modules/@opentelemetry/api/build/esm/internal/global-utils.js"() {
    init_version();
    init_semver();
    major = VERSION.split(".")[0];
    GLOBAL_OPENTELEMETRY_API_KEY = /* @__PURE__ */ Symbol.for(`opentelemetry.js.api.${major}`);
    _global = typeof globalThis === "object" ? globalThis : typeof self === "object" ? self : typeof window === "object" ? window : typeof global === "object" ? global : {};
  }
});

// node_modules/@opentelemetry/api/build/esm/diag/ComponentLogger.js
function logProxy(funcName, namespace, args) {
  const logger = getGlobal("diag");
  if (!logger) {
    return;
  }
  return logger[funcName](namespace, ...args);
}
var DiagComponentLogger;
var init_ComponentLogger = __esm({
  "node_modules/@opentelemetry/api/build/esm/diag/ComponentLogger.js"() {
    init_global_utils();
    DiagComponentLogger = class {
      constructor(props) {
        this._namespace = props.namespace || "DiagComponentLogger";
      }
      debug(...args) {
        return logProxy("debug", this._namespace, args);
      }
      error(...args) {
        return logProxy("error", this._namespace, args);
      }
      info(...args) {
        return logProxy("info", this._namespace, args);
      }
      warn(...args) {
        return logProxy("warn", this._namespace, args);
      }
      verbose(...args) {
        return logProxy("verbose", this._namespace, args);
      }
    };
  }
});

// node_modules/@opentelemetry/api/build/esm/diag/types.js
var DiagLogLevel;
var init_types = __esm({
  "node_modules/@opentelemetry/api/build/esm/diag/types.js"() {
    (function(DiagLogLevel2) {
      DiagLogLevel2[DiagLogLevel2["NONE"] = 0] = "NONE";
      DiagLogLevel2[DiagLogLevel2["ERROR"] = 30] = "ERROR";
      DiagLogLevel2[DiagLogLevel2["WARN"] = 50] = "WARN";
      DiagLogLevel2[DiagLogLevel2["INFO"] = 60] = "INFO";
      DiagLogLevel2[DiagLogLevel2["DEBUG"] = 70] = "DEBUG";
      DiagLogLevel2[DiagLogLevel2["VERBOSE"] = 80] = "VERBOSE";
      DiagLogLevel2[DiagLogLevel2["ALL"] = 9999] = "ALL";
    })(DiagLogLevel || (DiagLogLevel = {}));
  }
});

// node_modules/@opentelemetry/api/build/esm/diag/internal/logLevelLogger.js
function createLogLevelDiagLogger(maxLevel, logger) {
  if (maxLevel < DiagLogLevel.NONE) {
    maxLevel = DiagLogLevel.NONE;
  } else if (maxLevel > DiagLogLevel.ALL) {
    maxLevel = DiagLogLevel.ALL;
  }
  logger = logger || {};
  function _filterFunc(funcName, theLevel) {
    const theFunc = logger[funcName];
    if (typeof theFunc === "function" && maxLevel >= theLevel) {
      return theFunc.bind(logger);
    }
    return function() {
    };
  }
  return {
    error: _filterFunc("error", DiagLogLevel.ERROR),
    warn: _filterFunc("warn", DiagLogLevel.WARN),
    info: _filterFunc("info", DiagLogLevel.INFO),
    debug: _filterFunc("debug", DiagLogLevel.DEBUG),
    verbose: _filterFunc("verbose", DiagLogLevel.VERBOSE)
  };
}
var init_logLevelLogger = __esm({
  "node_modules/@opentelemetry/api/build/esm/diag/internal/logLevelLogger.js"() {
    init_types();
  }
});

// node_modules/@opentelemetry/api/build/esm/api/diag.js
var API_NAME, DiagAPI;
var init_diag = __esm({
  "node_modules/@opentelemetry/api/build/esm/api/diag.js"() {
    init_ComponentLogger();
    init_logLevelLogger();
    init_types();
    init_global_utils();
    API_NAME = "diag";
    DiagAPI = class _DiagAPI {
      /** Get the singleton instance of the DiagAPI API */
      static instance() {
        if (!this._instance) {
          this._instance = new _DiagAPI();
        }
        return this._instance;
      }
      /**
       * Private internal constructor
       * @private
       */
      constructor() {
        function _logProxy(funcName) {
          return function(...args) {
            const logger = getGlobal("diag");
            if (!logger)
              return;
            return logger[funcName](...args);
          };
        }
        const self2 = this;
        const setLogger = (logger, optionsOrLogLevel = { logLevel: DiagLogLevel.INFO }) => {
          var _a, _b, _c;
          if (logger === self2) {
            const err = new Error("Cannot use diag as the logger for itself. Please use a DiagLogger implementation like ConsoleDiagLogger or a custom implementation");
            self2.error((_a = err.stack) !== null && _a !== void 0 ? _a : err.message);
            return false;
          }
          if (typeof optionsOrLogLevel === "number") {
            optionsOrLogLevel = {
              logLevel: optionsOrLogLevel
            };
          }
          const oldLogger = getGlobal("diag");
          const newLogger = createLogLevelDiagLogger((_b = optionsOrLogLevel.logLevel) !== null && _b !== void 0 ? _b : DiagLogLevel.INFO, logger);
          if (oldLogger && !optionsOrLogLevel.suppressOverrideMessage) {
            const stack = (_c = new Error().stack) !== null && _c !== void 0 ? _c : "<failed to generate stacktrace>";
            oldLogger.warn(`Current logger will be overwritten from ${stack}`);
            newLogger.warn(`Current logger will overwrite one already registered from ${stack}`);
          }
          return registerGlobal("diag", newLogger, self2, true);
        };
        self2.setLogger = setLogger;
        self2.disable = () => {
          unregisterGlobal(API_NAME, self2);
        };
        self2.createComponentLogger = (options) => {
          return new DiagComponentLogger(options);
        };
        self2.verbose = _logProxy("verbose");
        self2.debug = _logProxy("debug");
        self2.info = _logProxy("info");
        self2.warn = _logProxy("warn");
        self2.error = _logProxy("error");
      }
    };
  }
});

// node_modules/@opentelemetry/api/build/esm/baggage/internal/symbol.js
var baggageEntryMetadataSymbol;
var init_symbol = __esm({
  "node_modules/@opentelemetry/api/build/esm/baggage/internal/symbol.js"() {
    baggageEntryMetadataSymbol = /* @__PURE__ */ Symbol("BaggageEntryMetadata");
  }
});

// node_modules/@opentelemetry/api/build/esm/baggage/utils.js
function baggageEntryMetadataFromString(str2) {
  if (typeof str2 !== "string") {
    diag.error(`Cannot create baggage metadata from unknown type: ${typeof str2}`);
    str2 = "";
  }
  return {
    __TYPE__: baggageEntryMetadataSymbol,
    toString() {
      return str2;
    }
  };
}
var diag;
var init_utils = __esm({
  "node_modules/@opentelemetry/api/build/esm/baggage/utils.js"() {
    init_diag();
    init_symbol();
    diag = DiagAPI.instance();
  }
});

// node_modules/@opentelemetry/api/build/esm/context/context.js
function createContextKey(description) {
  return Symbol.for(description);
}
var BaseContext, ROOT_CONTEXT;
var init_context = __esm({
  "node_modules/@opentelemetry/api/build/esm/context/context.js"() {
    BaseContext = class _BaseContext {
      /**
       * Construct a new context which inherits values from an optional parent context.
       *
       * @param parentContext a context from which to inherit values
       */
      constructor(parentContext) {
        const self2 = this;
        self2._currentContext = parentContext ? new Map(parentContext) : /* @__PURE__ */ new Map();
        self2.getValue = (key) => self2._currentContext.get(key);
        self2.setValue = (key, value) => {
          const context2 = new _BaseContext(self2._currentContext);
          context2._currentContext.set(key, value);
          return context2;
        };
        self2.deleteValue = (key) => {
          const context2 = new _BaseContext(self2._currentContext);
          context2._currentContext.delete(key);
          return context2;
        };
      }
    };
    ROOT_CONTEXT = new BaseContext();
  }
});

// node_modules/@opentelemetry/api/build/esm/metrics/NoopMeter.js
function createNoopMeter() {
  return NOOP_METER;
}
var NoopMeter, NoopMetric, NoopCounterMetric, NoopUpDownCounterMetric, NoopGaugeMetric, NoopHistogramMetric, NoopObservableMetric, NoopObservableCounterMetric, NoopObservableGaugeMetric, NoopObservableUpDownCounterMetric, NOOP_METER, NOOP_COUNTER_METRIC, NOOP_GAUGE_METRIC, NOOP_HISTOGRAM_METRIC, NOOP_UP_DOWN_COUNTER_METRIC, NOOP_OBSERVABLE_COUNTER_METRIC, NOOP_OBSERVABLE_GAUGE_METRIC, NOOP_OBSERVABLE_UP_DOWN_COUNTER_METRIC;
var init_NoopMeter = __esm({
  "node_modules/@opentelemetry/api/build/esm/metrics/NoopMeter.js"() {
    NoopMeter = class {
      constructor() {
      }
      /**
       * @see {@link Meter.createGauge}
       */
      createGauge(_name, _options) {
        return NOOP_GAUGE_METRIC;
      }
      /**
       * @see {@link Meter.createHistogram}
       */
      createHistogram(_name, _options) {
        return NOOP_HISTOGRAM_METRIC;
      }
      /**
       * @see {@link Meter.createCounter}
       */
      createCounter(_name, _options) {
        return NOOP_COUNTER_METRIC;
      }
      /**
       * @see {@link Meter.createUpDownCounter}
       */
      createUpDownCounter(_name, _options) {
        return NOOP_UP_DOWN_COUNTER_METRIC;
      }
      /**
       * @see {@link Meter.createObservableGauge}
       */
      createObservableGauge(_name, _options) {
        return NOOP_OBSERVABLE_GAUGE_METRIC;
      }
      /**
       * @see {@link Meter.createObservableCounter}
       */
      createObservableCounter(_name, _options) {
        return NOOP_OBSERVABLE_COUNTER_METRIC;
      }
      /**
       * @see {@link Meter.createObservableUpDownCounter}
       */
      createObservableUpDownCounter(_name, _options) {
        return NOOP_OBSERVABLE_UP_DOWN_COUNTER_METRIC;
      }
      /**
       * @see {@link Meter.addBatchObservableCallback}
       */
      addBatchObservableCallback(_callback, _observables) {
      }
      /**
       * @see {@link Meter.removeBatchObservableCallback}
       */
      removeBatchObservableCallback(_callback) {
      }
    };
    NoopMetric = class {
    };
    NoopCounterMetric = class extends NoopMetric {
      add(_value, _attributes) {
      }
    };
    NoopUpDownCounterMetric = class extends NoopMetric {
      add(_value, _attributes) {
      }
    };
    NoopGaugeMetric = class extends NoopMetric {
      record(_value, _attributes) {
      }
    };
    NoopHistogramMetric = class extends NoopMetric {
      record(_value, _attributes) {
      }
    };
    NoopObservableMetric = class {
      addCallback(_callback) {
      }
      removeCallback(_callback) {
      }
    };
    NoopObservableCounterMetric = class extends NoopObservableMetric {
    };
    NoopObservableGaugeMetric = class extends NoopObservableMetric {
    };
    NoopObservableUpDownCounterMetric = class extends NoopObservableMetric {
    };
    NOOP_METER = new NoopMeter();
    NOOP_COUNTER_METRIC = new NoopCounterMetric();
    NOOP_GAUGE_METRIC = new NoopGaugeMetric();
    NOOP_HISTOGRAM_METRIC = new NoopHistogramMetric();
    NOOP_UP_DOWN_COUNTER_METRIC = new NoopUpDownCounterMetric();
    NOOP_OBSERVABLE_COUNTER_METRIC = new NoopObservableCounterMetric();
    NOOP_OBSERVABLE_GAUGE_METRIC = new NoopObservableGaugeMetric();
    NOOP_OBSERVABLE_UP_DOWN_COUNTER_METRIC = new NoopObservableUpDownCounterMetric();
  }
});

// node_modules/@opentelemetry/api/build/esm/metrics/Metric.js
var ValueType;
var init_Metric = __esm({
  "node_modules/@opentelemetry/api/build/esm/metrics/Metric.js"() {
    (function(ValueType2) {
      ValueType2[ValueType2["INT"] = 0] = "INT";
      ValueType2[ValueType2["DOUBLE"] = 1] = "DOUBLE";
    })(ValueType || (ValueType = {}));
  }
});

// node_modules/@opentelemetry/api/build/esm/context/NoopContextManager.js
var NoopContextManager;
var init_NoopContextManager = __esm({
  "node_modules/@opentelemetry/api/build/esm/context/NoopContextManager.js"() {
    init_context();
    NoopContextManager = class {
      active() {
        return ROOT_CONTEXT;
      }
      with(_context, fn, thisArg, ...args) {
        return fn.call(thisArg, ...args);
      }
      bind(_context, target) {
        return target;
      }
      enable() {
        return this;
      }
      disable() {
        return this;
      }
    };
  }
});

// node_modules/@opentelemetry/api/build/esm/api/context.js
var API_NAME2, NOOP_CONTEXT_MANAGER, ContextAPI;
var init_context2 = __esm({
  "node_modules/@opentelemetry/api/build/esm/api/context.js"() {
    init_NoopContextManager();
    init_global_utils();
    init_diag();
    API_NAME2 = "context";
    NOOP_CONTEXT_MANAGER = new NoopContextManager();
    ContextAPI = class _ContextAPI {
      /** Empty private constructor prevents end users from constructing a new instance of the API */
      constructor() {
      }
      /** Get the singleton instance of the Context API */
      static getInstance() {
        if (!this._instance) {
          this._instance = new _ContextAPI();
        }
        return this._instance;
      }
      /**
       * Set the current context manager.
       *
       * @returns true if the context manager was successfully registered, else false
       */
      setGlobalContextManager(contextManager) {
        return registerGlobal(API_NAME2, contextManager, DiagAPI.instance());
      }
      /**
       * Get the currently active context
       */
      active() {
        return this._getContextManager().active();
      }
      /**
       * Execute a function with an active context
       *
       * @param context context to be active during function execution
       * @param fn function to execute in a context
       * @param thisArg optional receiver to be used for calling fn
       * @param args optional arguments forwarded to fn
       */
      with(context2, fn, thisArg, ...args) {
        return this._getContextManager().with(context2, fn, thisArg, ...args);
      }
      /**
       * Bind a context to a target function or event emitter
       *
       * @param context context to bind to the event emitter or function. Defaults to the currently active context
       * @param target function or event emitter to bind
       */
      bind(context2, target) {
        return this._getContextManager().bind(context2, target);
      }
      _getContextManager() {
        return getGlobal(API_NAME2) || NOOP_CONTEXT_MANAGER;
      }
      /** Disable and remove the global context manager */
      disable() {
        this._getContextManager().disable();
        unregisterGlobal(API_NAME2, DiagAPI.instance());
      }
    };
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/trace_flags.js
var TraceFlags;
var init_trace_flags = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/trace_flags.js"() {
    (function(TraceFlags2) {
      TraceFlags2[TraceFlags2["NONE"] = 0] = "NONE";
      TraceFlags2[TraceFlags2["SAMPLED"] = 1] = "SAMPLED";
    })(TraceFlags || (TraceFlags = {}));
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/invalid-span-constants.js
var INVALID_SPANID, INVALID_TRACEID, INVALID_SPAN_CONTEXT;
var init_invalid_span_constants = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/invalid-span-constants.js"() {
    init_trace_flags();
    INVALID_SPANID = "0000000000000000";
    INVALID_TRACEID = "00000000000000000000000000000000";
    INVALID_SPAN_CONTEXT = {
      traceId: INVALID_TRACEID,
      spanId: INVALID_SPANID,
      traceFlags: TraceFlags.NONE
    };
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/NonRecordingSpan.js
var NonRecordingSpan;
var init_NonRecordingSpan = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/NonRecordingSpan.js"() {
    init_invalid_span_constants();
    NonRecordingSpan = class {
      constructor(spanContext = INVALID_SPAN_CONTEXT) {
        this._spanContext = spanContext;
      }
      // Returns a SpanContext.
      spanContext() {
        return this._spanContext;
      }
      // By default does nothing
      setAttribute(_key, _value) {
        return this;
      }
      // By default does nothing
      setAttributes(_attributes) {
        return this;
      }
      // By default does nothing
      addEvent(_name, _attributes) {
        return this;
      }
      addLink(_link) {
        return this;
      }
      addLinks(_links) {
        return this;
      }
      // By default does nothing
      setStatus(_status) {
        return this;
      }
      // By default does nothing
      updateName(_name) {
        return this;
      }
      // By default does nothing
      end(_endTime) {
      }
      // isRecording always returns false for NonRecordingSpan.
      isRecording() {
        return false;
      }
      // By default does nothing
      recordException(_exception, _time) {
      }
    };
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/context-utils.js
function getSpan(context2) {
  return context2.getValue(SPAN_KEY) || void 0;
}
function getActiveSpan() {
  return getSpan(ContextAPI.getInstance().active());
}
function setSpan(context2, span) {
  return context2.setValue(SPAN_KEY, span);
}
function deleteSpan(context2) {
  return context2.deleteValue(SPAN_KEY);
}
function setSpanContext(context2, spanContext) {
  return setSpan(context2, new NonRecordingSpan(spanContext));
}
function getSpanContext(context2) {
  var _a;
  return (_a = getSpan(context2)) === null || _a === void 0 ? void 0 : _a.spanContext();
}
var SPAN_KEY;
var init_context_utils = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/context-utils.js"() {
    init_context();
    init_NonRecordingSpan();
    init_context2();
    SPAN_KEY = createContextKey("OpenTelemetry Context Key SPAN");
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/spancontext-utils.js
function isValidHex(id, length) {
  if (typeof id !== "string" || id.length !== length)
    return false;
  let r = 0;
  for (let i = 0; i < id.length; i += 4) {
    r += (isHex[id.charCodeAt(i)] | 0) + (isHex[id.charCodeAt(i + 1)] | 0) + (isHex[id.charCodeAt(i + 2)] | 0) + (isHex[id.charCodeAt(i + 3)] | 0);
  }
  return r === length;
}
function isValidTraceId(traceId) {
  return isValidHex(traceId, 32) && traceId !== INVALID_TRACEID;
}
function isValidSpanId(spanId) {
  return isValidHex(spanId, 16) && spanId !== INVALID_SPANID;
}
function isSpanContextValid(spanContext) {
  return isValidTraceId(spanContext.traceId) && isValidSpanId(spanContext.spanId);
}
function wrapSpanContext(spanContext) {
  return new NonRecordingSpan(spanContext);
}
var isHex;
var init_spancontext_utils = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/spancontext-utils.js"() {
    init_invalid_span_constants();
    init_NonRecordingSpan();
    isHex = new Uint8Array([
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      1,
      1,
      1,
      1,
      1,
      1,
      1,
      1,
      1,
      1,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      1,
      1,
      1,
      1,
      1,
      1,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      0,
      1,
      1,
      1,
      1,
      1,
      1
    ]);
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/NoopTracer.js
function isSpanContext(spanContext) {
  return spanContext !== null && typeof spanContext === "object" && "spanId" in spanContext && typeof spanContext["spanId"] === "string" && "traceId" in spanContext && typeof spanContext["traceId"] === "string" && "traceFlags" in spanContext && typeof spanContext["traceFlags"] === "number";
}
var contextApi, NoopTracer;
var init_NoopTracer = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/NoopTracer.js"() {
    init_context2();
    init_context_utils();
    init_NonRecordingSpan();
    init_spancontext_utils();
    contextApi = ContextAPI.getInstance();
    NoopTracer = class {
      // startSpan starts a noop span.
      startSpan(name, options, context2 = contextApi.active()) {
        const root = Boolean(options === null || options === void 0 ? void 0 : options.root);
        if (root) {
          return new NonRecordingSpan();
        }
        const parentFromContext = context2 && getSpanContext(context2);
        if (isSpanContext(parentFromContext) && isSpanContextValid(parentFromContext)) {
          return new NonRecordingSpan(parentFromContext);
        } else {
          return new NonRecordingSpan();
        }
      }
      startActiveSpan(name, arg2, arg3, arg4) {
        let opts;
        let ctx;
        let fn;
        if (arguments.length < 2) {
          return;
        } else if (arguments.length === 2) {
          fn = arg2;
        } else if (arguments.length === 3) {
          opts = arg2;
          fn = arg3;
        } else {
          opts = arg2;
          ctx = arg3;
          fn = arg4;
        }
        const parentContext = ctx !== null && ctx !== void 0 ? ctx : contextApi.active();
        const span = this.startSpan(name, opts, parentContext);
        const contextWithSpanSet = setSpan(parentContext, span);
        return contextApi.with(contextWithSpanSet, fn, void 0, span);
      }
    };
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/ProxyTracer.js
var NOOP_TRACER, ProxyTracer;
var init_ProxyTracer = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/ProxyTracer.js"() {
    init_NoopTracer();
    NOOP_TRACER = new NoopTracer();
    ProxyTracer = class {
      constructor(provider, name, version, options) {
        this._provider = provider;
        this.name = name;
        this.version = version;
        this.options = options;
      }
      startSpan(name, options, context2) {
        return this._getTracer().startSpan(name, options, context2);
      }
      startActiveSpan(_name, _options, _context, _fn) {
        const tracer = this._getTracer();
        return Reflect.apply(tracer.startActiveSpan, tracer, arguments);
      }
      /**
       * Try to get a tracer from the proxy tracer provider.
       * If the proxy tracer provider has no delegate, return a noop tracer.
       */
      _getTracer() {
        if (this._delegate) {
          return this._delegate;
        }
        const tracer = this._provider.getDelegateTracer(this.name, this.version, this.options);
        if (!tracer) {
          return NOOP_TRACER;
        }
        this._delegate = tracer;
        return this._delegate;
      }
    };
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/NoopTracerProvider.js
var NoopTracerProvider;
var init_NoopTracerProvider = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/NoopTracerProvider.js"() {
    init_NoopTracer();
    NoopTracerProvider = class {
      getTracer(_name, _version, _options) {
        return new NoopTracer();
      }
    };
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/ProxyTracerProvider.js
var NOOP_TRACER_PROVIDER, ProxyTracerProvider;
var init_ProxyTracerProvider = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/ProxyTracerProvider.js"() {
    init_ProxyTracer();
    init_NoopTracerProvider();
    NOOP_TRACER_PROVIDER = new NoopTracerProvider();
    ProxyTracerProvider = class {
      /**
       * Get a {@link ProxyTracer}
       */
      getTracer(name, version, options) {
        var _a;
        return (_a = this.getDelegateTracer(name, version, options)) !== null && _a !== void 0 ? _a : new ProxyTracer(this, name, version, options);
      }
      getDelegate() {
        var _a;
        return (_a = this._delegate) !== null && _a !== void 0 ? _a : NOOP_TRACER_PROVIDER;
      }
      /**
       * Set the delegate tracer provider
       */
      setDelegate(delegate) {
        this._delegate = delegate;
      }
      getDelegateTracer(name, version, options) {
        var _a;
        return (_a = this._delegate) === null || _a === void 0 ? void 0 : _a.getTracer(name, version, options);
      }
    };
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/SamplingResult.js
var SamplingDecision;
var init_SamplingResult = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/SamplingResult.js"() {
    (function(SamplingDecision3) {
      SamplingDecision3[SamplingDecision3["NOT_RECORD"] = 0] = "NOT_RECORD";
      SamplingDecision3[SamplingDecision3["RECORD"] = 1] = "RECORD";
      SamplingDecision3[SamplingDecision3["RECORD_AND_SAMPLED"] = 2] = "RECORD_AND_SAMPLED";
    })(SamplingDecision || (SamplingDecision = {}));
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/span_kind.js
var SpanKind;
var init_span_kind = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/span_kind.js"() {
    (function(SpanKind2) {
      SpanKind2[SpanKind2["INTERNAL"] = 0] = "INTERNAL";
      SpanKind2[SpanKind2["SERVER"] = 1] = "SERVER";
      SpanKind2[SpanKind2["CLIENT"] = 2] = "CLIENT";
      SpanKind2[SpanKind2["PRODUCER"] = 3] = "PRODUCER";
      SpanKind2[SpanKind2["CONSUMER"] = 4] = "CONSUMER";
    })(SpanKind || (SpanKind = {}));
  }
});

// node_modules/@opentelemetry/api/build/esm/trace/status.js
var SpanStatusCode;
var init_status = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace/status.js"() {
    (function(SpanStatusCode2) {
      SpanStatusCode2[SpanStatusCode2["UNSET"] = 0] = "UNSET";
      SpanStatusCode2[SpanStatusCode2["OK"] = 1] = "OK";
      SpanStatusCode2[SpanStatusCode2["ERROR"] = 2] = "ERROR";
    })(SpanStatusCode || (SpanStatusCode = {}));
  }
});

// node_modules/@opentelemetry/api/build/esm/context-api.js
var context;
var init_context_api = __esm({
  "node_modules/@opentelemetry/api/build/esm/context-api.js"() {
    init_context2();
    context = ContextAPI.getInstance();
  }
});

// node_modules/@opentelemetry/api/build/esm/diag-api.js
var diag2;
var init_diag_api = __esm({
  "node_modules/@opentelemetry/api/build/esm/diag-api.js"() {
    init_diag();
    diag2 = DiagAPI.instance();
  }
});

// node_modules/@opentelemetry/api/build/esm/api/trace.js
var API_NAME3, TraceAPI;
var init_trace = __esm({
  "node_modules/@opentelemetry/api/build/esm/api/trace.js"() {
    init_global_utils();
    init_ProxyTracerProvider();
    init_spancontext_utils();
    init_context_utils();
    init_diag();
    API_NAME3 = "trace";
    TraceAPI = class _TraceAPI {
      /** Empty private constructor prevents end users from constructing a new instance of the API */
      constructor() {
        this._proxyTracerProvider = new ProxyTracerProvider();
        this.wrapSpanContext = wrapSpanContext;
        this.isSpanContextValid = isSpanContextValid;
        this.deleteSpan = deleteSpan;
        this.getSpan = getSpan;
        this.getActiveSpan = getActiveSpan;
        this.getSpanContext = getSpanContext;
        this.setSpan = setSpan;
        this.setSpanContext = setSpanContext;
      }
      /** Get the singleton instance of the Trace API */
      static getInstance() {
        if (!this._instance) {
          this._instance = new _TraceAPI();
        }
        return this._instance;
      }
      /**
       * Set the current global tracer.
       *
       * @returns true if the tracer provider was successfully registered, else false
       */
      setGlobalTracerProvider(provider) {
        const success = registerGlobal(API_NAME3, this._proxyTracerProvider, DiagAPI.instance());
        if (success) {
          this._proxyTracerProvider.setDelegate(provider);
        }
        return success;
      }
      /**
       * Returns the global tracer provider.
       */
      getTracerProvider() {
        return getGlobal(API_NAME3) || this._proxyTracerProvider;
      }
      /**
       * Returns a tracer from the global tracer provider.
       */
      getTracer(name, version) {
        return this.getTracerProvider().getTracer(name, version);
      }
      /** Remove the global tracer provider */
      disable() {
        unregisterGlobal(API_NAME3, DiagAPI.instance());
        this._proxyTracerProvider = new ProxyTracerProvider();
      }
    };
  }
});

// node_modules/@opentelemetry/api/build/esm/trace-api.js
var trace;
var init_trace_api = __esm({
  "node_modules/@opentelemetry/api/build/esm/trace-api.js"() {
    init_trace();
    trace = TraceAPI.getInstance();
  }
});

// node_modules/@opentelemetry/api/build/esm/index.js
var init_esm = __esm({
  "node_modules/@opentelemetry/api/build/esm/index.js"() {
    init_utils();
    init_context();
    init_NoopMeter();
    init_Metric();
    init_SamplingResult();
    init_span_kind();
    init_status();
    init_trace_flags();
    init_spancontext_utils();
    init_invalid_span_constants();
    init_context_api();
    init_diag_api();
    init_trace_api();
  }
});

// src/contract.ts
import { createHash } from "node:crypto";
function safeToken(s) {
  if (typeof s !== "string") {
    return null;
  }
  return SAFE_TOKEN.test(s) ? s : null;
}
function splitPhase(phase) {
  if (!PHASE_GRAMMAR.test(phase)) {
    return null;
  }
  const dotIndex = phase.indexOf(".");
  return {
    workflow: phase.substring(0, dotIndex),
    step: phase.substring(dotIndex + 1)
  };
}
function isDetailKey(key) {
  return DETAIL_KEYS.has(key);
}
function parseDetail(detail) {
  const result = {
    step: null,
    mol: null,
    arm: null,
    parent: null,
    domain: null,
    bead: null,
    outcome: null
  };
  const trimmed = detail.trim();
  if (!trimmed) {
    return result;
  }
  const fields = trimmed.split(/\s+/);
  for (const field of fields) {
    const eqIndex = field.indexOf("=");
    if (eqIndex === -1) {
      continue;
    }
    const key = field.substring(0, eqIndex);
    const value = field.substring(eqIndex + 1);
    const token = safeToken(value);
    if (isDetailKey(key)) {
      result[key] = token;
    }
  }
  return result;
}
function parsePositionLine(line) {
  let normalized = line;
  if (normalized.endsWith("\n")) {
    normalized = normalized.slice(0, -1);
    if (normalized.endsWith("\r")) {
      normalized = normalized.slice(0, -1);
    }
  }
  const spaceIndex = normalized.indexOf(" ");
  const phase = spaceIndex === -1 ? normalized : normalized.substring(0, spaceIndex);
  const detail = spaceIndex === -1 ? "" : normalized.substring(spaceIndex + 1);
  if (!PHASE_GRAMMAR.test(phase)) {
    return null;
  }
  return {
    phase,
    detail,
    tokens: parseDetail(detail)
  };
}
function deriveSpanId(traceIdHex, identity2) {
  if (!/^[0-9a-f]{32}$/.test(traceIdHex)) {
    throw new Error(`Invalid trace ID: ${traceIdHex}`);
  }
  const traceIdBytes = Buffer.from(traceIdHex, "hex");
  const identityBytes = Buffer.from(identity2, "utf8");
  const hash = createHash("sha256");
  hash.update(traceIdBytes);
  hash.update(Buffer.from([0]));
  hash.update(identityBytes);
  const hashBytes = hash.digest();
  const spanIdBytes = hashBytes.slice(0, 8);
  if (spanIdBytes.every((b) => b === 0)) {
    spanIdBytes[7] = 1;
  }
  return spanIdBytes.toString("hex");
}
function identityStep(seq) {
  return `step:${seq}`;
}
function formatTraceparent(traceId, spanId) {
  return `00-${traceId}-${spanId}-01`;
}
function parseTraceparent(s) {
  if (typeof s !== "string") {
    return null;
  }
  const m = TRACEPARENT.exec(s);
  if (m === null) {
    return null;
  }
  const traceId = m[1];
  const spanId = m[2];
  if (ALL_ZEROS.test(traceId) || ALL_ZEROS.test(spanId)) {
    return null;
  }
  return {
    traceId,
    spanId,
    flags: parseInt(m[3], 16)
  };
}
var SAFE_TOKEN, PHASE_GRAMMAR, TRACEPARENT, ALL_ZEROS, DETAIL_KEYS;
var init_contract = __esm({
  "src/contract.ts"() {
    "use strict";
    SAFE_TOKEN = /^[a-z0-9][a-z0-9._-]{0,127}$/;
    PHASE_GRAMMAR = /^[a-z][a-z0-9-]*\.[a-z][a-z0-9-]*$/;
    TRACEPARENT = /^00-([0-9a-f]{32})-([0-9a-f]{16})-([0-9a-f]{2})$/;
    ALL_ZEROS = /^0+$/;
    DETAIL_KEYS = /* @__PURE__ */ new Set([
      "step",
      "mol",
      "arm",
      "parent",
      "domain",
      "bead",
      "outcome"
    ]);
  }
});

// node_modules/@opentelemetry/core/build/esm/trace/suppress-tracing.js
function suppressTracing(context2) {
  return context2.setValue(SUPPRESS_TRACING_KEY, true);
}
function isTracingSuppressed(context2) {
  return context2.getValue(SUPPRESS_TRACING_KEY) === true;
}
var SUPPRESS_TRACING_KEY;
var init_suppress_tracing = __esm({
  "node_modules/@opentelemetry/core/build/esm/trace/suppress-tracing.js"() {
    init_esm();
    SUPPRESS_TRACING_KEY = createContextKey("OpenTelemetry SDK Context Key SUPPRESS_TRACING");
  }
});

// node_modules/@opentelemetry/core/build/esm/baggage/constants.js
var BAGGAGE_KEY_PAIR_SEPARATOR, BAGGAGE_PROPERTIES_SEPARATOR, BAGGAGE_ITEMS_SEPARATOR;
var init_constants = __esm({
  "node_modules/@opentelemetry/core/build/esm/baggage/constants.js"() {
    BAGGAGE_KEY_PAIR_SEPARATOR = "=";
    BAGGAGE_PROPERTIES_SEPARATOR = ";";
    BAGGAGE_ITEMS_SEPARATOR = ",";
  }
});

// node_modules/@opentelemetry/core/build/esm/baggage/utils.js
function parsePairKeyValue(entry) {
  if (!entry)
    return;
  const metadataSeparatorIndex = entry.indexOf(BAGGAGE_PROPERTIES_SEPARATOR);
  const keyPairPart = metadataSeparatorIndex === -1 ? entry : entry.substring(0, metadataSeparatorIndex);
  const separatorIndex = keyPairPart.indexOf(BAGGAGE_KEY_PAIR_SEPARATOR);
  if (separatorIndex <= 0)
    return;
  const rawKey = keyPairPart.substring(0, separatorIndex).trim();
  const rawValue = keyPairPart.substring(separatorIndex + 1).trim();
  if (!rawKey || !rawValue)
    return;
  let key;
  let value;
  try {
    key = decodeURIComponent(rawKey);
    value = decodeURIComponent(rawValue);
  } catch {
    return;
  }
  let metadata;
  if (metadataSeparatorIndex !== -1 && metadataSeparatorIndex < entry.length - 1) {
    const metadataString = entry.substring(metadataSeparatorIndex + 1);
    metadata = baggageEntryMetadataFromString(metadataString);
  }
  return { key, value, metadata };
}
function parseKeyPairsIntoRecord(value) {
  const result = {};
  if (typeof value === "string" && value.length > 0) {
    value.split(BAGGAGE_ITEMS_SEPARATOR).forEach((entry) => {
      const keyPair = parsePairKeyValue(entry);
      if (keyPair !== void 0 && keyPair.value.length > 0) {
        result[keyPair.key] = keyPair.value;
      }
    });
  }
  return result;
}
var init_utils2 = __esm({
  "node_modules/@opentelemetry/core/build/esm/baggage/utils.js"() {
    init_esm();
    init_constants();
  }
});

// node_modules/@opentelemetry/core/build/esm/common/attributes.js
function sanitizeAttributes(attributes) {
  const out = {};
  if (typeof attributes !== "object" || attributes == null) {
    return out;
  }
  for (const key in attributes) {
    if (!Object.prototype.hasOwnProperty.call(attributes, key)) {
      continue;
    }
    if (!isAttributeKey(key)) {
      diag2.warn(`Invalid attribute key: ${key}`);
      continue;
    }
    const val = attributes[key];
    if (!isAttributeValue(val)) {
      diag2.warn(`Invalid attribute value set for key: ${key}`);
      continue;
    }
    if (Array.isArray(val)) {
      out[key] = val.slice();
    } else {
      out[key] = val;
    }
  }
  return out;
}
function isAttributeKey(key) {
  return typeof key === "string" && key !== "";
}
function isAttributeValue(val) {
  if (val == null) {
    return true;
  }
  if (Array.isArray(val)) {
    return isHomogeneousAttributeValueArray(val);
  }
  return isValidPrimitiveAttributeValueType(typeof val);
}
function isHomogeneousAttributeValueArray(arr) {
  let type;
  for (const element of arr) {
    if (element == null)
      continue;
    const elementType = typeof element;
    if (elementType === type) {
      continue;
    }
    if (!type) {
      if (isValidPrimitiveAttributeValueType(elementType)) {
        type = elementType;
        continue;
      }
      return false;
    }
    return false;
  }
  return true;
}
function isValidPrimitiveAttributeValueType(valType) {
  switch (valType) {
    case "number":
    case "boolean":
    case "string":
      return true;
  }
  return false;
}
var init_attributes = __esm({
  "node_modules/@opentelemetry/core/build/esm/common/attributes.js"() {
    init_esm();
  }
});

// node_modules/@opentelemetry/core/build/esm/common/logging-error-handler.js
function loggingErrorHandler() {
  return (ex) => {
    diag2.error(stringifyException(ex));
  };
}
function stringifyException(ex) {
  if (typeof ex === "string") {
    return ex;
  } else {
    return JSON.stringify(flattenException(ex));
  }
}
function flattenException(ex) {
  const result = {};
  let current = ex;
  while (current !== null) {
    Object.getOwnPropertyNames(current).forEach((propertyName) => {
      if (result[propertyName])
        return;
      const value = current[propertyName];
      if (value) {
        result[propertyName] = String(value);
      }
    });
    current = Object.getPrototypeOf(current);
  }
  return result;
}
var init_logging_error_handler = __esm({
  "node_modules/@opentelemetry/core/build/esm/common/logging-error-handler.js"() {
    init_esm();
  }
});

// node_modules/@opentelemetry/core/build/esm/common/global-error-handler.js
function globalErrorHandler(ex) {
  try {
    delegateHandler(ex);
  } catch {
  }
}
var delegateHandler;
var init_global_error_handler = __esm({
  "node_modules/@opentelemetry/core/build/esm/common/global-error-handler.js"() {
    init_logging_error_handler();
    delegateHandler = loggingErrorHandler();
  }
});

// node_modules/@opentelemetry/core/build/esm/platform/node/environment.js
import { inspect } from "util";
function getNumberFromEnv(key) {
  const raw = process.env[key];
  if (raw == null || raw.trim() === "") {
    return void 0;
  }
  const value = Number(raw);
  if (isNaN(value)) {
    diag2.warn(`Unknown value ${inspect(raw)} for ${key}, expected a number, using defaults`);
    return void 0;
  }
  return value;
}
function getStringFromEnv(key) {
  const raw = process.env[key];
  if (raw == null || raw.trim() === "") {
    return void 0;
  }
  return raw;
}
var init_environment = __esm({
  "node_modules/@opentelemetry/core/build/esm/platform/node/environment.js"() {
    init_esm();
  }
});

// node_modules/@opentelemetry/core/build/esm/version.js
var VERSION2;
var init_version2 = __esm({
  "node_modules/@opentelemetry/core/build/esm/version.js"() {
    VERSION2 = "2.12.0";
  }
});

// node_modules/@opentelemetry/semantic-conventions/build/esm/trace/SemanticAttributes.js
var init_SemanticAttributes = __esm({
  "node_modules/@opentelemetry/semantic-conventions/build/esm/trace/SemanticAttributes.js"() {
  }
});

// node_modules/@opentelemetry/semantic-conventions/build/esm/trace/index.js
var init_trace2 = __esm({
  "node_modules/@opentelemetry/semantic-conventions/build/esm/trace/index.js"() {
    init_SemanticAttributes();
  }
});

// node_modules/@opentelemetry/semantic-conventions/build/esm/resource/SemanticResourceAttributes.js
var init_SemanticResourceAttributes = __esm({
  "node_modules/@opentelemetry/semantic-conventions/build/esm/resource/SemanticResourceAttributes.js"() {
  }
});

// node_modules/@opentelemetry/semantic-conventions/build/esm/resource/index.js
var init_resource = __esm({
  "node_modules/@opentelemetry/semantic-conventions/build/esm/resource/index.js"() {
    init_SemanticResourceAttributes();
  }
});

// node_modules/@opentelemetry/semantic-conventions/build/esm/stable_attributes.js
var ATTR_ERROR_TYPE, ATTR_EXCEPTION_MESSAGE, ATTR_EXCEPTION_STACKTRACE, ATTR_EXCEPTION_TYPE, ATTR_SERVICE_NAME, ATTR_TELEMETRY_SDK_LANGUAGE, TELEMETRY_SDK_LANGUAGE_VALUE_NODEJS, ATTR_TELEMETRY_SDK_NAME, ATTR_TELEMETRY_SDK_VERSION;
var init_stable_attributes = __esm({
  "node_modules/@opentelemetry/semantic-conventions/build/esm/stable_attributes.js"() {
    ATTR_ERROR_TYPE = "error.type";
    ATTR_EXCEPTION_MESSAGE = "exception.message";
    ATTR_EXCEPTION_STACKTRACE = "exception.stacktrace";
    ATTR_EXCEPTION_TYPE = "exception.type";
    ATTR_SERVICE_NAME = "service.name";
    ATTR_TELEMETRY_SDK_LANGUAGE = "telemetry.sdk.language";
    TELEMETRY_SDK_LANGUAGE_VALUE_NODEJS = "nodejs";
    ATTR_TELEMETRY_SDK_NAME = "telemetry.sdk.name";
    ATTR_TELEMETRY_SDK_VERSION = "telemetry.sdk.version";
  }
});

// node_modules/@opentelemetry/semantic-conventions/build/esm/stable_metrics.js
var init_stable_metrics = __esm({
  "node_modules/@opentelemetry/semantic-conventions/build/esm/stable_metrics.js"() {
  }
});

// node_modules/@opentelemetry/semantic-conventions/build/esm/stable_events.js
var init_stable_events = __esm({
  "node_modules/@opentelemetry/semantic-conventions/build/esm/stable_events.js"() {
  }
});

// node_modules/@opentelemetry/semantic-conventions/build/esm/index.js
var init_esm2 = __esm({
  "node_modules/@opentelemetry/semantic-conventions/build/esm/index.js"() {
    init_trace2();
    init_resource();
    init_stable_attributes();
    init_stable_metrics();
    init_stable_events();
  }
});

// node_modules/@opentelemetry/core/build/esm/semconv.js
var ATTR_PROCESS_RUNTIME_NAME;
var init_semconv = __esm({
  "node_modules/@opentelemetry/core/build/esm/semconv.js"() {
    ATTR_PROCESS_RUNTIME_NAME = "process.runtime.name";
  }
});

// node_modules/@opentelemetry/core/build/esm/platform/node/sdk-info.js
var SDK_INFO;
var init_sdk_info = __esm({
  "node_modules/@opentelemetry/core/build/esm/platform/node/sdk-info.js"() {
    init_version2();
    init_esm2();
    init_semconv();
    SDK_INFO = {
      [ATTR_TELEMETRY_SDK_NAME]: "opentelemetry",
      [ATTR_PROCESS_RUNTIME_NAME]: "node",
      [ATTR_TELEMETRY_SDK_LANGUAGE]: TELEMETRY_SDK_LANGUAGE_VALUE_NODEJS,
      [ATTR_TELEMETRY_SDK_VERSION]: VERSION2
    };
  }
});

// node_modules/@opentelemetry/core/build/esm/platform/node/index.js
var otperformance;
var init_node = __esm({
  "node_modules/@opentelemetry/core/build/esm/platform/node/index.js"() {
    init_environment();
    init_sdk_info();
    otperformance = performance;
  }
});

// node_modules/@opentelemetry/core/build/esm/platform/index.js
var init_platform = __esm({
  "node_modules/@opentelemetry/core/build/esm/platform/index.js"() {
    init_node();
  }
});

// node_modules/@opentelemetry/core/build/esm/common/time.js
function millisToHrTime(epochMillis) {
  const epochSeconds = epochMillis / 1e3;
  const seconds = Math.trunc(epochSeconds);
  const nanos = Math.round(epochMillis % 1e3 * MILLISECONDS_TO_NANOSECONDS);
  return [seconds, nanos];
}
function hrTime(performanceNow) {
  const timeOrigin = millisToHrTime(otperformance.timeOrigin);
  const now = millisToHrTime(typeof performanceNow === "number" ? performanceNow : otperformance.now());
  return addHrTimes(timeOrigin, now);
}
function timeInputToHrTime(time) {
  if (isTimeInputHrTime(time)) {
    return time;
  } else if (typeof time === "number") {
    if (time < otperformance.timeOrigin / 2) {
      return hrTime(time);
    } else {
      return millisToHrTime(time);
    }
  } else if (time instanceof Date) {
    return millisToHrTime(time.getTime());
  } else {
    throw TypeError("Invalid input type");
  }
}
function hrTimeDuration(startTime, endTime) {
  let seconds = endTime[0] - startTime[0];
  let nanos = endTime[1] - startTime[1];
  if (nanos < 0) {
    seconds -= 1;
    nanos += SECOND_TO_NANOSECONDS;
  }
  return [seconds, nanos];
}
function hrTimeToMicroseconds(time) {
  return time[0] * 1e6 + time[1] / 1e3;
}
function hrTimeToMilliseconds(time) {
  return time[0] * 1e3 + time[1] / 1e6;
}
function hrTimeToSeconds(time) {
  return time[0] + time[1] / SECOND_TO_NANOSECONDS;
}
function isTimeInputHrTime(value) {
  return Array.isArray(value) && value.length === 2 && typeof value[0] === "number" && typeof value[1] === "number";
}
function isTimeInput(value) {
  return isTimeInputHrTime(value) || typeof value === "number" || value instanceof Date;
}
function addHrTimes(time1, time2) {
  const out = [time1[0] + time2[0], time1[1] + time2[1]];
  if (out[1] >= SECOND_TO_NANOSECONDS) {
    out[1] -= SECOND_TO_NANOSECONDS;
    out[0] += 1;
  }
  return out;
}
var NANOSECOND_DIGITS, NANOSECOND_DIGITS_IN_MILLIS, MILLISECONDS_TO_NANOSECONDS, SECOND_TO_NANOSECONDS;
var init_time = __esm({
  "node_modules/@opentelemetry/core/build/esm/common/time.js"() {
    init_platform();
    NANOSECOND_DIGITS = 9;
    NANOSECOND_DIGITS_IN_MILLIS = 6;
    MILLISECONDS_TO_NANOSECONDS = Math.pow(10, NANOSECOND_DIGITS_IN_MILLIS);
    SECOND_TO_NANOSECONDS = Math.pow(10, NANOSECOND_DIGITS);
  }
});

// node_modules/@opentelemetry/core/build/esm/ExportResult.js
var ExportResultCode;
var init_ExportResult = __esm({
  "node_modules/@opentelemetry/core/build/esm/ExportResult.js"() {
    (function(ExportResultCode2) {
      ExportResultCode2[ExportResultCode2["SUCCESS"] = 0] = "SUCCESS";
      ExportResultCode2[ExportResultCode2["FAILED"] = 1] = "FAILED";
    })(ExportResultCode || (ExportResultCode = {}));
  }
});

// node_modules/@opentelemetry/core/build/esm/utils/lodash.merge.js
function isPlainObject(value) {
  if (!isObjectLike(value) || baseGetTag(value) !== objectTag) {
    return false;
  }
  const proto = getPrototypeOf(value);
  if (proto === null) {
    return true;
  }
  const Ctor = hasOwnProperty.call(proto, "constructor") && proto.constructor;
  return typeof Ctor == "function" && Ctor instanceof Ctor && funcToString.call(Ctor) === objectCtorString;
}
function isObjectLike(value) {
  return value != null && typeof value == "object";
}
function baseGetTag(value) {
  if (value == null) {
    return value === void 0 ? undefinedTag : nullTag;
  }
  return symToStringTag && symToStringTag in Object(value) ? getRawTag(value) : objectToString(value);
}
function getRawTag(value) {
  const isOwn = hasOwnProperty.call(value, symToStringTag), tag = value[symToStringTag];
  let unmasked = false;
  try {
    value[symToStringTag] = void 0;
    unmasked = true;
  } catch {
  }
  const result = nativeObjectToString.call(value);
  if (unmasked) {
    if (isOwn) {
      value[symToStringTag] = tag;
    } else {
      delete value[symToStringTag];
    }
  }
  return result;
}
function objectToString(value) {
  return nativeObjectToString.call(value);
}
var objectTag, nullTag, undefinedTag, funcProto, funcToString, objectCtorString, getPrototypeOf, objectProto, hasOwnProperty, symToStringTag, nativeObjectToString;
var init_lodash_merge = __esm({
  "node_modules/@opentelemetry/core/build/esm/utils/lodash.merge.js"() {
    objectTag = "[object Object]";
    nullTag = "[object Null]";
    undefinedTag = "[object Undefined]";
    funcProto = Function.prototype;
    funcToString = funcProto.toString;
    objectCtorString = funcToString.call(Object);
    getPrototypeOf = Object.getPrototypeOf;
    objectProto = Object.prototype;
    hasOwnProperty = objectProto.hasOwnProperty;
    symToStringTag = Symbol ? Symbol.toStringTag : void 0;
    nativeObjectToString = objectProto.toString;
  }
});

// node_modules/@opentelemetry/core/build/esm/utils/merge.js
function merge(...args) {
  let result = args.shift();
  const objects = /* @__PURE__ */ new WeakMap();
  while (args.length > 0) {
    result = mergeTwoObjects(result, args.shift(), 0, objects);
  }
  return result;
}
function takeValue(value) {
  if (isArray(value)) {
    return value.slice();
  }
  return value;
}
function mergeTwoObjects(one, two, level = 0, objects) {
  let result;
  if (level > MAX_LEVEL) {
    return void 0;
  }
  level++;
  if (isPrimitive(one) || isPrimitive(two) || isFunction(two)) {
    result = takeValue(two);
  } else if (isArray(one)) {
    result = one.slice();
    if (isArray(two)) {
      for (let i = 0, j = two.length; i < j; i++) {
        result.push(takeValue(two[i]));
      }
    } else if (isObject(two)) {
      const keys = Object.keys(two);
      for (let i = 0, j = keys.length; i < j; i++) {
        const key = keys[i];
        if (key === "__proto__" || key === "constructor" || key === "prototype") {
          continue;
        }
        result[key] = takeValue(two[key]);
      }
    }
  } else if (isObject(one)) {
    if (isObject(two)) {
      if (!shouldMerge(one, two)) {
        return two;
      }
      result = Object.assign({}, one);
      const keys = Object.keys(two);
      for (let i = 0, j = keys.length; i < j; i++) {
        const key = keys[i];
        if (key === "__proto__" || key === "constructor" || key === "prototype") {
          continue;
        }
        const twoValue = two[key];
        if (isPrimitive(twoValue)) {
          if (typeof twoValue === "undefined") {
            delete result[key];
          } else {
            result[key] = twoValue;
          }
        } else {
          const obj1 = result[key];
          const obj2 = twoValue;
          if (wasObjectReferenced(one, key, objects) || wasObjectReferenced(two, key, objects)) {
            delete result[key];
          } else {
            if (isObject(obj1) && isObject(obj2)) {
              const arr1 = objects.get(obj1) || [];
              const arr2 = objects.get(obj2) || [];
              arr1.push({ obj: one, key });
              arr2.push({ obj: two, key });
              objects.set(obj1, arr1);
              objects.set(obj2, arr2);
            }
            result[key] = mergeTwoObjects(result[key], twoValue, level, objects);
          }
        }
      }
    } else {
      result = two;
    }
  }
  return result;
}
function wasObjectReferenced(obj, key, objects) {
  const arr = objects.get(obj[key]) || [];
  for (let i = 0, j = arr.length; i < j; i++) {
    const info = arr[i];
    if (info.key === key && info.obj === obj) {
      return true;
    }
  }
  return false;
}
function isArray(value) {
  return Array.isArray(value);
}
function isFunction(value) {
  return typeof value === "function";
}
function isObject(value) {
  return !isPrimitive(value) && !isArray(value) && !isFunction(value) && typeof value === "object";
}
function isPrimitive(value) {
  return typeof value === "string" || typeof value === "number" || typeof value === "boolean" || typeof value === "undefined" || value instanceof Date || value instanceof RegExp || value === null;
}
function shouldMerge(one, two) {
  if (!isPlainObject(one) || !isPlainObject(two)) {
    return false;
  }
  return true;
}
var MAX_LEVEL;
var init_merge = __esm({
  "node_modules/@opentelemetry/core/build/esm/utils/merge.js"() {
    init_lodash_merge();
    MAX_LEVEL = 20;
  }
});

// node_modules/@opentelemetry/core/build/esm/utils/timeout.js
function callWithTimeout(promise, timeout) {
  let timeoutHandle;
  const timeoutPromise = new Promise(function timeoutFunction(_resolve, reject) {
    timeoutHandle = setTimeout(function timeoutHandler() {
      reject(new TimeoutError("Operation timed out."));
    }, timeout);
  });
  return Promise.race([promise, timeoutPromise]).then((result) => {
    clearTimeout(timeoutHandle);
    return result;
  }, (reason) => {
    clearTimeout(timeoutHandle);
    throw reason;
  });
}
var TimeoutError;
var init_timeout = __esm({
  "node_modules/@opentelemetry/core/build/esm/utils/timeout.js"() {
    TimeoutError = class _TimeoutError extends Error {
      constructor(message) {
        super(message);
        Object.setPrototypeOf(this, _TimeoutError.prototype);
      }
    };
  }
});

// node_modules/@opentelemetry/core/build/esm/utils/promise.js
var Deferred;
var init_promise = __esm({
  "node_modules/@opentelemetry/core/build/esm/utils/promise.js"() {
    Deferred = class {
      _promise;
      _resolve;
      _reject;
      constructor() {
        this._promise = new Promise((resolve3, reject) => {
          this._resolve = resolve3;
          this._reject = reject;
        });
      }
      get promise() {
        return this._promise;
      }
      resolve(val) {
        this._resolve(val);
      }
      reject(err) {
        this._reject(err);
      }
    };
  }
});

// node_modules/@opentelemetry/core/build/esm/utils/callback.js
var BindOnceFuture;
var init_callback = __esm({
  "node_modules/@opentelemetry/core/build/esm/utils/callback.js"() {
    init_promise();
    BindOnceFuture = class {
      _isCalled = false;
      _deferred = new Deferred();
      _callback;
      _that;
      constructor(callback, that) {
        this._callback = callback;
        this._that = that;
      }
      get isCalled() {
        return this._isCalled;
      }
      get promise() {
        return this._deferred.promise;
      }
      call(...args) {
        if (!this._isCalled) {
          this._isCalled = true;
          try {
            Promise.resolve(this._callback.call(this._that, ...args)).then((val) => this._deferred.resolve(val), (err) => this._deferred.reject(err));
          } catch (err) {
            this._deferred.reject(err);
          }
        }
        return this._deferred.promise;
      }
    };
  }
});

// node_modules/@opentelemetry/core/build/esm/internal/exporter.js
function _export(exporter, arg) {
  return new Promise((resolve3) => {
    context.with(suppressTracing(context.active()), () => {
      exporter.export(arg, resolve3);
    });
  });
}
var init_exporter = __esm({
  "node_modules/@opentelemetry/core/build/esm/internal/exporter.js"() {
    init_esm();
    init_suppress_tracing();
  }
});

// node_modules/@opentelemetry/core/build/esm/index.js
var internal;
var init_esm3 = __esm({
  "node_modules/@opentelemetry/core/build/esm/index.js"() {
    init_attributes();
    init_global_error_handler();
    init_time();
    init_ExportResult();
    init_utils2();
    init_platform();
    init_suppress_tracing();
    init_merge();
    init_timeout();
    init_callback();
    init_exporter();
    internal = {
      _export
    };
  }
});

// node_modules/@opentelemetry/resources/build/esm/default-service-name.js
function defaultServiceName() {
  if (serviceName === void 0) {
    try {
      const argv0 = globalThis.process.argv0;
      serviceName = argv0 ? `unknown_service:${argv0}` : "unknown_service";
    } catch {
      serviceName = "unknown_service";
    }
  }
  return serviceName;
}
var serviceName;
var init_default_service_name = __esm({
  "node_modules/@opentelemetry/resources/build/esm/default-service-name.js"() {
  }
});

// node_modules/@opentelemetry/resources/build/esm/utils.js
var isPromiseLike;
var init_utils3 = __esm({
  "node_modules/@opentelemetry/resources/build/esm/utils.js"() {
    isPromiseLike = (val) => {
      return val !== null && typeof val === "object" && typeof val.then === "function";
    };
  }
});

// node_modules/@opentelemetry/resources/build/esm/ResourceImpl.js
function resourceFromAttributes(attributes, options) {
  return ResourceImpl.FromAttributeList(Object.entries(attributes), options);
}
function defaultResource() {
  return resourceFromAttributes({
    [ATTR_SERVICE_NAME]: defaultServiceName(),
    [ATTR_TELEMETRY_SDK_LANGUAGE]: SDK_INFO[ATTR_TELEMETRY_SDK_LANGUAGE],
    [ATTR_TELEMETRY_SDK_NAME]: SDK_INFO[ATTR_TELEMETRY_SDK_NAME],
    [ATTR_TELEMETRY_SDK_VERSION]: SDK_INFO[ATTR_TELEMETRY_SDK_VERSION]
  });
}
function guardedRawAttributes(attributes) {
  return attributes.map(([k, v]) => {
    if (isPromiseLike(v)) {
      return [
        k,
        v.catch((err) => {
          diag2.debug("promise rejection for resource attribute: %s - %s", k, err);
          return void 0;
        })
      ];
    }
    return [k, v];
  });
}
function validateSchemaUrl(schemaUrl) {
  if (typeof schemaUrl === "string" || schemaUrl === void 0) {
    return schemaUrl;
  }
  diag2.warn("Schema URL must be string or undefined, got %s. Schema URL will be ignored.", schemaUrl);
  return void 0;
}
function mergeSchemaUrl(old, updating) {
  const oldSchemaUrl = old?.schemaUrl;
  const updatingSchemaUrl = updating?.schemaUrl;
  const isOldEmpty = oldSchemaUrl === void 0 || oldSchemaUrl === "";
  const isUpdatingEmpty = updatingSchemaUrl === void 0 || updatingSchemaUrl === "";
  if (isOldEmpty) {
    return updatingSchemaUrl;
  }
  if (isUpdatingEmpty) {
    return oldSchemaUrl;
  }
  if (oldSchemaUrl === updatingSchemaUrl) {
    return oldSchemaUrl;
  }
  diag2.warn('Schema URL merge conflict: old resource has "%s", updating resource has "%s". Resulting resource will have undefined Schema URL.', oldSchemaUrl, updatingSchemaUrl);
  return void 0;
}
var ResourceImpl;
var init_ResourceImpl = __esm({
  "node_modules/@opentelemetry/resources/build/esm/ResourceImpl.js"() {
    init_esm();
    init_esm3();
    init_esm2();
    init_default_service_name();
    init_utils3();
    ResourceImpl = class _ResourceImpl {
      _rawAttributes;
      _asyncAttributesPending = false;
      _schemaUrl;
      _memoizedAttributes;
      static FromAttributeList(attributes, options) {
        const res = new _ResourceImpl({}, options);
        res._rawAttributes = guardedRawAttributes(attributes);
        res._asyncAttributesPending = attributes.filter(([_, val]) => isPromiseLike(val)).length > 0;
        return res;
      }
      constructor(resource, options) {
        const attributes = resource.attributes ?? {};
        this._rawAttributes = Object.entries(attributes).map(([k, v]) => {
          if (isPromiseLike(v)) {
            this._asyncAttributesPending = true;
          }
          return [k, v];
        });
        this._rawAttributes = guardedRawAttributes(this._rawAttributes);
        this._schemaUrl = validateSchemaUrl(options?.schemaUrl);
      }
      get asyncAttributesPending() {
        return this._asyncAttributesPending;
      }
      async waitForAsyncAttributes() {
        if (!this.asyncAttributesPending) {
          return;
        }
        for (let i = 0; i < this._rawAttributes.length; i++) {
          const [k, v] = this._rawAttributes[i];
          this._rawAttributes[i] = [k, isPromiseLike(v) ? await v : v];
        }
        this._asyncAttributesPending = false;
      }
      get attributes() {
        if (this.asyncAttributesPending) {
          diag2.error("Accessing resource attributes before async attributes settled");
        }
        if (this._memoizedAttributes) {
          return this._memoizedAttributes;
        }
        const attrs = {};
        for (const [k, v] of this._rawAttributes) {
          if (isPromiseLike(v)) {
            diag2.debug(`Unsettled resource attribute ${k} skipped`);
            continue;
          }
          if (v != null) {
            attrs[k] ??= v;
          }
        }
        if (!this._asyncAttributesPending) {
          this._memoizedAttributes = attrs;
        }
        return attrs;
      }
      getRawAttributes() {
        return this._rawAttributes;
      }
      get schemaUrl() {
        return this._schemaUrl;
      }
      merge(resource) {
        if (resource == null)
          return this;
        const mergedSchemaUrl = mergeSchemaUrl(this, resource);
        const mergedOptions = mergedSchemaUrl ? { schemaUrl: mergedSchemaUrl } : void 0;
        return _ResourceImpl.FromAttributeList([...resource.getRawAttributes(), ...this.getRawAttributes()], mergedOptions);
      }
    };
  }
});

// node_modules/@opentelemetry/resources/build/esm/index.js
var init_esm4 = __esm({
  "node_modules/@opentelemetry/resources/build/esm/index.js"() {
    init_ResourceImpl();
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/enums.js
var ExceptionEventName;
var init_enums = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/enums.js"() {
    ExceptionEventName = "exception";
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/inspect.js
function settledResourceAttributes(resource) {
  const attrs = {};
  for (const [k, v] of resource.getRawAttributes()) {
    if (typeof v?.then === "function") {
      continue;
    }
    if (v != null) {
      attrs[k] ??= v;
    }
  }
  return attrs;
}
function formatInspect(className, payload, depth, options, inspect2) {
  if (typeof depth === "number" && depth < 0) {
    const tag = `[${className}]`;
    return options?.stylize ? options.stylize(tag, "special") : tag;
  }
  if (typeof inspect2 !== "function" || !options) {
    return payload;
  }
  const childOptions = {
    ...options,
    depth: options.depth == null ? options.depth : options.depth - 1
  };
  return `${className} ${inspect2(payload, childOptions)}`;
}
var inspectCustom;
var init_inspect = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/inspect.js"() {
    inspectCustom = /* @__PURE__ */ Symbol.for("nodejs.util.inspect.custom");
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/Span.js
var SpanImpl;
var init_Span = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/Span.js"() {
    init_esm();
    init_esm3();
    init_esm2();
    init_enums();
    init_inspect();
    SpanImpl = class {
      // Below properties are included to implement ReadableSpan for export
      // purposes but are not intended to be written-to directly.
      _spanContext;
      kind;
      parentSpanContext;
      attributes = {};
      links = [];
      events = [];
      startTime;
      resource;
      instrumentationScope;
      _droppedAttributesCount = 0;
      _droppedEventsCount = 0;
      _droppedLinksCount = 0;
      _attributesCount = 0;
      name;
      status = {
        code: SpanStatusCode.UNSET
      };
      endTime = [0, 0];
      _ended = false;
      _duration = [-1, -1];
      _spanProcessor;
      _spanLimits;
      _attributeValueLengthLimit;
      _recordEndMetrics;
      _performanceStartTime;
      _performanceOffset;
      _startTimeProvided;
      /**
       * Constructs a new SpanImpl instance.
       */
      constructor(opts) {
        const now = Date.now();
        this._spanContext = opts.spanContext;
        this._performanceStartTime = otperformance.now();
        this._performanceOffset = now - (this._performanceStartTime + otperformance.timeOrigin);
        this._startTimeProvided = opts.startTime != null;
        this._spanLimits = opts.spanLimits;
        this._attributeValueLengthLimit = this._spanLimits.attributeValueLengthLimit ?? 0;
        this._spanProcessor = opts.spanProcessor;
        this.name = opts.name;
        this.parentSpanContext = opts.parentSpanContext;
        this.kind = opts.kind;
        if (opts.links) {
          for (const link of opts.links) {
            this.addLink(link);
          }
        }
        this.startTime = this._getTime(opts.startTime ?? now);
        this.resource = opts.resource;
        this.instrumentationScope = opts.scope;
        this._recordEndMetrics = opts.recordEndMetrics;
        if (opts.attributes != null) {
          this.setAttributes(opts.attributes);
        }
        this._spanProcessor.onStart(this, opts.context);
      }
      spanContext() {
        return this._spanContext;
      }
      setAttribute(key, value) {
        if (value == null || this._isSpanEnded())
          return this;
        if (key.length === 0) {
          diag2.warn(`Invalid attribute key: ${key}`);
          return this;
        }
        if (!isAttributeValue(value)) {
          diag2.warn(`Invalid attribute value set for key: ${key}`);
          return this;
        }
        const { attributeCountLimit } = this._spanLimits;
        const isNewKey = !Object.prototype.hasOwnProperty.call(this.attributes, key);
        if (attributeCountLimit !== void 0 && this._attributesCount >= attributeCountLimit && isNewKey) {
          this._droppedAttributesCount++;
          return this;
        }
        this.attributes[key] = this._truncateToSize(value);
        if (isNewKey) {
          this._attributesCount++;
        }
        return this;
      }
      setAttributes(attributes) {
        for (const key in attributes) {
          if (Object.prototype.hasOwnProperty.call(attributes, key)) {
            this.setAttribute(key, attributes[key]);
          }
        }
        return this;
      }
      /**
       *
       * @param name Span Name
       * @param [attributesOrStartTime] Span attributes or start time
       *     if type is {@type TimeInput} and 3rd param is undefined
       * @param [timeStamp] Specified time stamp for the event
       */
      addEvent(name, attributesOrStartTime, timeStamp) {
        if (this._isSpanEnded())
          return this;
        const { eventCountLimit } = this._spanLimits;
        if (eventCountLimit === 0) {
          diag2.warn("No events allowed.");
          this._droppedEventsCount++;
          return this;
        }
        if (eventCountLimit !== void 0 && this.events.length >= eventCountLimit) {
          if (this._droppedEventsCount === 0) {
            diag2.debug("Dropping extra events.");
          }
          this.events.shift();
          this._droppedEventsCount++;
        }
        if (isTimeInput(attributesOrStartTime)) {
          if (!isTimeInput(timeStamp)) {
            timeStamp = attributesOrStartTime;
          }
          attributesOrStartTime = void 0;
        }
        const sanitized = sanitizeAttributes(attributesOrStartTime);
        const { attributePerEventCountLimit } = this._spanLimits;
        const attributes = {};
        let droppedAttributesCount = 0;
        let eventAttributesCount = 0;
        for (const attr in sanitized) {
          if (!Object.prototype.hasOwnProperty.call(sanitized, attr)) {
            continue;
          }
          const attrVal = sanitized[attr];
          if (attributePerEventCountLimit !== void 0 && eventAttributesCount >= attributePerEventCountLimit) {
            droppedAttributesCount++;
            continue;
          }
          attributes[attr] = this._truncateToSize(attrVal);
          eventAttributesCount++;
        }
        this.events.push({
          name,
          attributes,
          time: this._getTime(timeStamp),
          droppedAttributesCount
        });
        return this;
      }
      addLink(link) {
        if (this._isSpanEnded())
          return this;
        const { linkCountLimit } = this._spanLimits;
        if (linkCountLimit === 0) {
          this._droppedLinksCount++;
          return this;
        }
        if (linkCountLimit !== void 0 && this.links.length >= linkCountLimit) {
          if (this._droppedLinksCount === 0) {
            diag2.debug("Dropping extra links.");
          }
          this.links.shift();
          this._droppedLinksCount++;
        }
        const { attributePerLinkCountLimit } = this._spanLimits;
        const sanitized = sanitizeAttributes(link.attributes);
        const attributes = {};
        let droppedAttributesCount = 0;
        let linkAttributesCount = 0;
        for (const attr in sanitized) {
          if (!Object.prototype.hasOwnProperty.call(sanitized, attr)) {
            continue;
          }
          const attrVal = sanitized[attr];
          if (attributePerLinkCountLimit !== void 0 && linkAttributesCount >= attributePerLinkCountLimit) {
            droppedAttributesCount++;
            continue;
          }
          attributes[attr] = this._truncateToSize(attrVal);
          linkAttributesCount++;
        }
        const processedLink = { context: link.context };
        if (linkAttributesCount > 0) {
          processedLink.attributes = attributes;
        }
        if (droppedAttributesCount > 0) {
          processedLink.droppedAttributesCount = droppedAttributesCount;
        }
        this.links.push(processedLink);
        return this;
      }
      addLinks(links) {
        for (const link of links) {
          this.addLink(link);
        }
        return this;
      }
      setStatus(status) {
        if (this._isSpanEnded())
          return this;
        if (status.code === SpanStatusCode.UNSET)
          return this;
        if (this.status.code === SpanStatusCode.OK)
          return this;
        const newStatus = { code: status.code };
        if (status.code === SpanStatusCode.ERROR) {
          if (typeof status.message === "string") {
            newStatus.message = status.message;
          } else if (status.message != null) {
            diag2.warn(`Dropping invalid status.message of type '${typeof status.message}', expected 'string'`);
          }
        }
        this.status = newStatus;
        return this;
      }
      updateName(name) {
        if (this._isSpanEnded())
          return this;
        this.name = name;
        return this;
      }
      end(endTime) {
        if (this._isSpanEnded()) {
          diag2.error(`${this.name} ${this._spanContext.traceId}-${this._spanContext.spanId} - You can only call end() on a span once.`);
          return;
        }
        this.endTime = this._getTime(endTime);
        this._duration = hrTimeDuration(this.startTime, this.endTime);
        if (this._duration[0] < 0) {
          diag2.warn("Inconsistent start and end time, startTime > endTime. Setting span duration to 0ms.", this.startTime, this.endTime);
          this.endTime = this.startTime.slice();
          this._duration = [0, 0];
        }
        if (this._droppedEventsCount > 0) {
          diag2.warn(`Dropped ${this._droppedEventsCount} events because eventCountLimit reached`);
        }
        if (this._droppedLinksCount > 0) {
          diag2.warn(`Dropped ${this._droppedLinksCount} links because linkCountLimit reached`);
        }
        if (this._spanProcessor.onEnding) {
          this._spanProcessor.onEnding(this);
        }
        this._recordEndMetrics?.();
        this._ended = true;
        this._spanProcessor.onEnd(this);
      }
      _getTime(inp) {
        if (typeof inp === "number" && inp <= otperformance.now()) {
          return hrTime(inp + this._performanceOffset);
        }
        if (typeof inp === "number") {
          return millisToHrTime(inp);
        }
        if (inp instanceof Date) {
          return millisToHrTime(inp.getTime());
        }
        if (isTimeInputHrTime(inp)) {
          return inp;
        }
        if (this._startTimeProvided) {
          return millisToHrTime(Date.now());
        }
        const msDuration = otperformance.now() - this._performanceStartTime;
        return addHrTimes(this.startTime, millisToHrTime(msDuration));
      }
      isRecording() {
        return this._ended === false;
      }
      recordException(exception, time) {
        const attributes = {};
        if (typeof exception === "string") {
          attributes[ATTR_EXCEPTION_MESSAGE] = exception;
        } else if (exception) {
          if (exception.code) {
            attributes[ATTR_EXCEPTION_TYPE] = exception.code.toString();
          } else if (exception.name) {
            attributes[ATTR_EXCEPTION_TYPE] = exception.name;
          }
          if (exception.message) {
            attributes[ATTR_EXCEPTION_MESSAGE] = exception.message;
          }
          if (exception.stack) {
            attributes[ATTR_EXCEPTION_STACKTRACE] = exception.stack;
          }
        }
        if (attributes[ATTR_EXCEPTION_TYPE] || attributes[ATTR_EXCEPTION_MESSAGE]) {
          this.addEvent(ExceptionEventName, attributes, time);
        } else {
          diag2.warn(`Failed to record an exception ${exception}`);
        }
      }
      get duration() {
        return this._duration;
      }
      get ended() {
        return this._ended;
      }
      get droppedAttributesCount() {
        return this._droppedAttributesCount;
      }
      get droppedEventsCount() {
        return this._droppedEventsCount;
      }
      get droppedLinksCount() {
        return this._droppedLinksCount;
      }
      _isSpanEnded() {
        if (this._ended) {
          const error = new Error(`Operation attempted on ended Span {traceId: ${this._spanContext.traceId}, spanId: ${this._spanContext.spanId}}`);
          diag2.warn(`Cannot execute the operation on ended Span {traceId: ${this._spanContext.traceId}, spanId: ${this._spanContext.spanId}}`, error);
        }
        return this._ended;
      }
      // Utility function to truncate given value within size
      // for value type of string, will truncate to given limit
      // for type of non-string, will return same value
      _truncateToLimitUtil(value, limit) {
        if (value.length <= limit) {
          return value;
        }
        return value.substring(0, limit);
      }
      /**
       * If the given attribute value is of type string and has more characters than given {@code attributeValueLengthLimit} then
       * return string with truncated to {@code attributeValueLengthLimit} characters
       *
       * If the given attribute value is array of strings then
       * return new array of strings with each element truncated to {@code attributeValueLengthLimit} characters
       *
       * Otherwise return same Attribute {@code value}
       *
       * @param value Attribute value
       * @returns truncated attribute value if required, otherwise same value
       */
      _truncateToSize(value) {
        const limit = this._attributeValueLengthLimit;
        if (limit <= 0) {
          diag2.warn(`Attribute value limit must be positive, got ${limit}`);
          return value;
        }
        if (typeof value === "string") {
          return this._truncateToLimitUtil(value, limit);
        }
        if (Array.isArray(value)) {
          return value.map((val) => typeof val === "string" ? this._truncateToLimitUtil(val, limit) : val);
        }
        return value;
      }
      [inspectCustom](depth, options, inspect2) {
        const payload = {
          name: this.name,
          kind: this.kind,
          spanContext: this._spanContext,
          parentSpanContext: this.parentSpanContext,
          status: this.status,
          startTime: this.startTime,
          endTime: this.endTime,
          duration: this._duration,
          ended: this._ended,
          attributes: this.attributes,
          events: this.events,
          links: this.links,
          droppedAttributesCount: this._droppedAttributesCount,
          droppedEventsCount: this._droppedEventsCount,
          droppedLinksCount: this._droppedLinksCount,
          instrumentationScope: this.instrumentationScope,
          resource: { attributes: settledResourceAttributes(this.resource) }
        };
        return formatInspect("SpanImpl", payload, depth, options, inspect2);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/Sampler.js
var SamplingDecision2;
var init_Sampler = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/Sampler.js"() {
    (function(SamplingDecision3) {
      SamplingDecision3[SamplingDecision3["NOT_RECORD"] = 0] = "NOT_RECORD";
      SamplingDecision3[SamplingDecision3["RECORD"] = 1] = "RECORD";
      SamplingDecision3[SamplingDecision3["RECORD_AND_SAMPLED"] = 2] = "RECORD_AND_SAMPLED";
    })(SamplingDecision2 || (SamplingDecision2 = {}));
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/semconv.js
var ATTR_OTEL_COMPONENT_NAME, ATTR_OTEL_COMPONENT_TYPE, ATTR_OTEL_SPAN_PARENT_ORIGIN, ATTR_OTEL_SPAN_SAMPLING_RESULT, METRIC_OTEL_SDK_PROCESSOR_SPAN_PROCESSED, METRIC_OTEL_SDK_PROCESSOR_SPAN_QUEUE_CAPACITY, METRIC_OTEL_SDK_PROCESSOR_SPAN_QUEUE_SIZE, METRIC_OTEL_SDK_SPAN_LIVE, METRIC_OTEL_SDK_SPAN_STARTED, OTEL_COMPONENT_TYPE_VALUE_BATCHING_SPAN_PROCESSOR, OTEL_COMPONENT_TYPE_VALUE_SIMPLE_SPAN_PROCESSOR;
var init_semconv2 = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/semconv.js"() {
    ATTR_OTEL_COMPONENT_NAME = "otel.component.name";
    ATTR_OTEL_COMPONENT_TYPE = "otel.component.type";
    ATTR_OTEL_SPAN_PARENT_ORIGIN = "otel.span.parent.origin";
    ATTR_OTEL_SPAN_SAMPLING_RESULT = "otel.span.sampling_result";
    METRIC_OTEL_SDK_PROCESSOR_SPAN_PROCESSED = "otel.sdk.processor.span.processed";
    METRIC_OTEL_SDK_PROCESSOR_SPAN_QUEUE_CAPACITY = "otel.sdk.processor.span.queue.capacity";
    METRIC_OTEL_SDK_PROCESSOR_SPAN_QUEUE_SIZE = "otel.sdk.processor.span.queue.size";
    METRIC_OTEL_SDK_SPAN_LIVE = "otel.sdk.span.live";
    METRIC_OTEL_SDK_SPAN_STARTED = "otel.sdk.span.started";
    OTEL_COMPONENT_TYPE_VALUE_BATCHING_SPAN_PROCESSOR = "batching_span_processor";
    OTEL_COMPONENT_TYPE_VALUE_SIMPLE_SPAN_PROCESSOR = "simple_span_processor";
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/TracerMetrics.js
function parentOrigin(parentSpanContext) {
  if (!parentSpanContext) {
    return "none";
  }
  if (parentSpanContext.isRemote) {
    return "remote";
  }
  return "local";
}
function samplingDecisionToString(decision) {
  switch (decision) {
    case SamplingDecision2.RECORD_AND_SAMPLED:
      return "RECORD_AND_SAMPLE";
    case SamplingDecision2.RECORD:
      return "RECORD_ONLY";
    case SamplingDecision2.NOT_RECORD:
      return "DROP";
  }
}
var TracerMetrics;
var init_TracerMetrics = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/TracerMetrics.js"() {
    init_Sampler();
    init_semconv2();
    TracerMetrics = class {
      startedSpans;
      liveSpans;
      constructor(meter) {
        this.startedSpans = meter.createCounter(METRIC_OTEL_SDK_SPAN_STARTED, {
          unit: "{span}",
          description: "The number of created spans."
        });
        this.liveSpans = meter.createUpDownCounter(METRIC_OTEL_SDK_SPAN_LIVE, {
          unit: "{span}",
          description: "The number of currently live spans."
        });
      }
      startSpan(parentSpanCtx, samplingDecision) {
        const samplingDecisionStr = samplingDecisionToString(samplingDecision);
        this.startedSpans.add(1, {
          [ATTR_OTEL_SPAN_PARENT_ORIGIN]: parentOrigin(parentSpanCtx),
          [ATTR_OTEL_SPAN_SAMPLING_RESULT]: samplingDecisionStr
        });
        if (samplingDecision === SamplingDecision2.NOT_RECORD) {
          return () => {
          };
        }
        const liveSpanAttributes = {
          [ATTR_OTEL_SPAN_SAMPLING_RESULT]: samplingDecisionStr
        };
        this.liveSpans.add(1, liveSpanAttributes);
        return () => {
          this.liveSpans.add(-1, liveSpanAttributes);
        };
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/version.js
var VERSION3;
var init_version3 = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/version.js"() {
    VERSION3 = "2.12.0";
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/Tracer.js
var Tracer;
var init_Tracer = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/Tracer.js"() {
    init_esm();
    init_esm3();
    init_Span();
    init_TracerMetrics();
    init_version3();
    init_inspect();
    Tracer = class {
      _sampler;
      _spanLimits;
      _idGenerator;
      instrumentationScope;
      _resource;
      _spanProcessor;
      _tracerMetrics;
      /**
       * Constructs a new Tracer instance.
       */
      constructor(instrumentationScope, options) {
        this.instrumentationScope = instrumentationScope;
        this._sampler = options.sampler;
        this._spanLimits = options.spanLimits;
        this._resource = options.resource;
        this._idGenerator = options.idGenerator;
        this._spanProcessor = options.spanProcessor;
        const meter = options.meterProvider.getMeter("@opentelemetry/sdk-trace", VERSION3);
        this._tracerMetrics = new TracerMetrics(meter);
      }
      /**
       * Starts a new Span or returns the default NoopSpan based on the sampling
       * decision.
       */
      startSpan(name, options = {}, context2 = context.active()) {
        if (options.root) {
          context2 = trace.deleteSpan(context2);
        }
        const parentSpan = trace.getSpan(context2);
        if (isTracingSuppressed(context2)) {
          diag2.debug("Instrumentation suppressed, returning Noop Span");
          const nonRecordingSpan = trace.wrapSpanContext(INVALID_SPAN_CONTEXT);
          return nonRecordingSpan;
        }
        const parentSpanContext = parentSpan?.spanContext();
        const spanId = this._idGenerator.generateSpanId();
        let validParentSpanContext;
        let traceId;
        let traceState;
        if (!parentSpanContext || !trace.isSpanContextValid(parentSpanContext)) {
          traceId = this._idGenerator.generateTraceId();
        } else {
          traceId = parentSpanContext.traceId;
          traceState = parentSpanContext.traceState;
          validParentSpanContext = parentSpanContext;
        }
        const spanKind = options.kind ?? SpanKind.INTERNAL;
        const links = (options.links ?? []).map((link) => {
          return {
            context: link.context,
            attributes: sanitizeAttributes(link.attributes)
          };
        });
        const attributes = sanitizeAttributes(options.attributes);
        const samplingResult = this._sampler.shouldSample(context2, traceId, name, spanKind, attributes, links);
        const recordEndMetrics = this._tracerMetrics.startSpan(parentSpanContext, samplingResult.decision);
        traceState = samplingResult.traceState ?? traceState;
        const traceFlags = samplingResult.decision === SamplingDecision.RECORD_AND_SAMPLED ? TraceFlags.SAMPLED : TraceFlags.NONE;
        const spanContext = { traceId, spanId, traceFlags, traceState };
        if (samplingResult.decision === SamplingDecision.NOT_RECORD) {
          diag2.debug("Recording is off, propagating context in a non-recording span");
          const nonRecordingSpan = trace.wrapSpanContext(spanContext);
          return nonRecordingSpan;
        }
        const initAttributes = sanitizeAttributes(Object.assign(attributes, samplingResult.attributes));
        const span = new SpanImpl({
          resource: this._resource,
          scope: this.instrumentationScope,
          context: context2,
          spanContext,
          name,
          kind: spanKind,
          links,
          parentSpanContext: validParentSpanContext,
          attributes: initAttributes,
          startTime: options.startTime,
          spanProcessor: this._spanProcessor,
          spanLimits: this._spanLimits,
          recordEndMetrics
        });
        return span;
      }
      startActiveSpan(name, arg2, arg3, arg4) {
        let opts;
        let ctx;
        let fn;
        if (arguments.length < 2) {
          return;
        } else if (arguments.length === 2) {
          fn = arg2;
        } else if (arguments.length === 3) {
          opts = arg2;
          fn = arg3;
        } else {
          opts = arg2;
          ctx = arg3;
          fn = arg4;
        }
        const parentContext = ctx ?? context.active();
        const span = this.startSpan(name, opts, parentContext);
        const contextWithSpanSet = trace.setSpan(parentContext, span);
        return context.with(contextWithSpanSet, fn, void 0, span);
      }
      [inspectCustom](depth, options, inspect2) {
        const payload = {
          instrumentationScope: this.instrumentationScope,
          resource: { attributes: settledResourceAttributes(this._resource) },
          spanLimits: this._spanLimits
        };
        return formatInspect("Tracer", payload, depth, options, inspect2);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/MultiSpanProcessor.js
var MultiSpanProcessor;
var init_MultiSpanProcessor = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/MultiSpanProcessor.js"() {
    init_esm3();
    MultiSpanProcessor = class {
      _spanProcessors;
      constructor(spanProcessors) {
        this._spanProcessors = spanProcessors;
      }
      forceFlush() {
        const promises = [];
        for (const spanProcessor of this._spanProcessors) {
          promises.push(spanProcessor.forceFlush());
        }
        return new Promise((resolve3) => {
          Promise.all(promises).then(() => {
            resolve3();
          }).catch((error) => {
            globalErrorHandler(error || new Error("MultiSpanProcessor: forceFlush failed"));
            resolve3();
          });
        });
      }
      onStart(span, context2) {
        for (const spanProcessor of this._spanProcessors) {
          spanProcessor.onStart(span, context2);
        }
      }
      onEnding(span) {
        for (const spanProcessor of this._spanProcessors) {
          if (spanProcessor.onEnding) {
            spanProcessor.onEnding(span);
          }
        }
      }
      onEnd(span) {
        for (const spanProcessor of this._spanProcessors) {
          spanProcessor.onEnd(span);
        }
      }
      shutdown() {
        const promises = [];
        for (const spanProcessor of this._spanProcessors) {
          promises.push(spanProcessor.shutdown());
        }
        return new Promise((resolve3, reject) => {
          Promise.all(promises).then(() => {
            resolve3();
          }, reject);
        });
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/sampler/AlwaysOffSampler.js
var AlwaysOffSampler;
var init_AlwaysOffSampler = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/sampler/AlwaysOffSampler.js"() {
    init_Sampler();
    AlwaysOffSampler = class {
      shouldSample() {
        return {
          decision: SamplingDecision2.NOT_RECORD
        };
      }
      toString() {
        return "AlwaysOffSampler";
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/sampler/AlwaysOnSampler.js
var AlwaysOnSampler;
var init_AlwaysOnSampler = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/sampler/AlwaysOnSampler.js"() {
    init_Sampler();
    AlwaysOnSampler = class {
      shouldSample() {
        return {
          decision: SamplingDecision2.RECORD_AND_SAMPLED
        };
      }
      toString() {
        return "AlwaysOnSampler";
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/sampler/ParentBasedSampler.js
var ParentBasedSampler;
var init_ParentBasedSampler = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/sampler/ParentBasedSampler.js"() {
    init_esm();
    init_esm3();
    init_AlwaysOffSampler();
    init_AlwaysOnSampler();
    ParentBasedSampler = class {
      _root;
      _remoteParentSampled;
      _remoteParentNotSampled;
      _localParentSampled;
      _localParentNotSampled;
      constructor(config) {
        this._root = config.root;
        if (!this._root) {
          globalErrorHandler(new Error("ParentBasedSampler must have a root sampler configured"));
          this._root = new AlwaysOnSampler();
        }
        this._remoteParentSampled = config.remoteParentSampled ?? new AlwaysOnSampler();
        this._remoteParentNotSampled = config.remoteParentNotSampled ?? new AlwaysOffSampler();
        this._localParentSampled = config.localParentSampled ?? new AlwaysOnSampler();
        this._localParentNotSampled = config.localParentNotSampled ?? new AlwaysOffSampler();
      }
      shouldSample(context2, traceId, spanName, spanKind, attributes, links) {
        const parentContext = trace.getSpanContext(context2);
        if (!parentContext || !isSpanContextValid(parentContext)) {
          return this._root.shouldSample(context2, traceId, spanName, spanKind, attributes, links);
        }
        if (parentContext.isRemote) {
          if (parentContext.traceFlags & TraceFlags.SAMPLED) {
            return this._remoteParentSampled.shouldSample(context2, traceId, spanName, spanKind, attributes, links);
          }
          return this._remoteParentNotSampled.shouldSample(context2, traceId, spanName, spanKind, attributes, links);
        }
        if (parentContext.traceFlags & TraceFlags.SAMPLED) {
          return this._localParentSampled.shouldSample(context2, traceId, spanName, spanKind, attributes, links);
        }
        return this._localParentNotSampled.shouldSample(context2, traceId, spanName, spanKind, attributes, links);
      }
      toString() {
        return `ParentBased{root=${this._root.toString()}, remoteParentSampled=${this._remoteParentSampled.toString()}, remoteParentNotSampled=${this._remoteParentNotSampled.toString()}, localParentSampled=${this._localParentSampled.toString()}, localParentNotSampled=${this._localParentNotSampled.toString()}}`;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/export/SpanProcessorMetrics.js
var componentCounter, SpanProcessorMetrics;
var init_SpanProcessorMetrics = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/export/SpanProcessorMetrics.js"() {
    init_esm2();
    init_semconv2();
    componentCounter = /* @__PURE__ */ new Map();
    SpanProcessorMetrics = class {
      processedSpans;
      queueSize;
      queueSizeCallback;
      standardAttrs;
      droppedAttrs;
      constructor(componentType, meter, queueConfig) {
        const counter = componentCounter.get(componentType) ?? 0;
        componentCounter.set(componentType, counter + 1);
        this.standardAttrs = {
          [ATTR_OTEL_COMPONENT_TYPE]: componentType,
          [ATTR_OTEL_COMPONENT_NAME]: `${componentType}/${counter}`
        };
        this.droppedAttrs = {
          ...this.standardAttrs,
          [ATTR_ERROR_TYPE]: "queue_full"
        };
        this.processedSpans = meter.createCounter(METRIC_OTEL_SDK_PROCESSOR_SPAN_PROCESSED, {
          unit: "{span}",
          description: "The number of spans for which the processing has finished, either successful or failed."
        });
        if (queueConfig) {
          const { capacity, getQueueSize } = queueConfig;
          const queueCapacity = meter.createUpDownCounter(METRIC_OTEL_SDK_PROCESSOR_SPAN_QUEUE_CAPACITY, {
            unit: "{span}",
            description: "The maximum number of spans the queue of a given instance of an SDK span processor can hold."
          });
          queueCapacity.add(capacity, this.standardAttrs);
          this.queueSize = meter.createObservableUpDownCounter(METRIC_OTEL_SDK_PROCESSOR_SPAN_QUEUE_SIZE, {
            unit: "{span}",
            description: "The number of spans in the queue of a given instance of an SDK span processor."
          });
          this.queueSizeCallback = (result) => result.observe(getQueueSize(), this.standardAttrs);
          this.queueSize.addCallback(this.queueSizeCallback);
        }
      }
      dropSpans(count) {
        this.processedSpans.add(count, this.droppedAttrs);
      }
      finishSpans(count, error) {
        if (!error) {
          this.processedSpans.add(count, this.standardAttrs);
          return;
        }
        const attrs = {
          ...this.standardAttrs,
          [ATTR_ERROR_TYPE]: error.name
        };
        this.processedSpans.add(count, attrs);
      }
      shutdown() {
        if (this.queueSize && this.queueSizeCallback) {
          this.queueSize.removeCallback(this.queueSizeCallback);
        }
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/export/BatchSpanProcessorBase.js
var BatchSpanProcessorBase;
var init_BatchSpanProcessorBase = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/export/BatchSpanProcessorBase.js"() {
    init_esm();
    init_esm3();
    init_SpanProcessorMetrics();
    init_semconv2();
    BatchSpanProcessorBase = class {
      _maxExportBatchSize;
      _maxQueueSize;
      _scheduledDelayMillis;
      _exportTimeoutMillis;
      _exporter;
      _metrics;
      _isExporting = false;
      _finishedSpans = [];
      _timer;
      _shutdownOnce;
      _droppedSpansCount = 0;
      constructor(options) {
        this._exporter = options.exporter;
        this._maxExportBatchSize = options.maxExportBatchSize ?? 512;
        this._maxQueueSize = options.maxQueueSize ?? 2048;
        this._scheduledDelayMillis = options.scheduledDelayMillis ?? 5e3;
        this._exportTimeoutMillis = options.exportTimeoutMillis ?? 3e4;
        this._shutdownOnce = new BindOnceFuture(this._shutdown, this);
        if (this._maxExportBatchSize > this._maxQueueSize) {
          diag2.warn("BatchSpanProcessor: maxExportBatchSize must be smaller or equal to maxQueueSize, setting maxExportBatchSize to match maxQueueSize");
          this._maxExportBatchSize = this._maxQueueSize;
        }
        const meter = options.selfObsMeterProvider ? options.selfObsMeterProvider.getMeter("@opentelemetry/sdk-trace") : createNoopMeter();
        this._metrics = new SpanProcessorMetrics(OTEL_COMPONENT_TYPE_VALUE_BATCHING_SPAN_PROCESSOR, meter, {
          capacity: this._maxQueueSize,
          getQueueSize: () => this._finishedSpans.length
        });
      }
      forceFlush() {
        if (this._shutdownOnce.isCalled) {
          return this._shutdownOnce.promise;
        }
        return this._flushAll();
      }
      // does nothing.
      onStart(_span, _parentContext) {
      }
      onEnd(span) {
        if (this._shutdownOnce.isCalled) {
          return;
        }
        if ((span.spanContext().traceFlags & TraceFlags.SAMPLED) === 0) {
          return;
        }
        this._addToBuffer(span);
      }
      shutdown() {
        return this._shutdownOnce.call();
      }
      _shutdown() {
        return Promise.resolve().then(() => {
          return this.onShutdown();
        }).then(() => {
          return this._flushAll();
        }).then(() => {
          this._metrics.shutdown();
          return this._exporter.shutdown();
        });
      }
      /** Add a span in the buffer. */
      _addToBuffer(span) {
        if (this._finishedSpans.length >= this._maxQueueSize) {
          if (this._droppedSpansCount === 0) {
            diag2.debug("maxQueueSize reached, dropping spans");
          }
          this._droppedSpansCount++;
          this._metrics.dropSpans(1);
          return;
        }
        if (this._droppedSpansCount > 0) {
          diag2.warn(`Dropped ${this._droppedSpansCount} spans because maxQueueSize reached`);
          this._droppedSpansCount = 0;
        }
        this._finishedSpans.push(span);
        this._maybeStartTimer();
      }
      /**
       * Send all spans to the exporter respecting the batch size limit
       * This function is used only on forceFlush or shutdown,
       * for all other cases _flush should be used
       * */
      _flushAll() {
        return new Promise((resolve3, reject) => {
          const promises = [];
          const count = Math.ceil(this._finishedSpans.length / this._maxExportBatchSize);
          for (let i = 0, j = count; i < j; i++) {
            promises.push(this._flushOneBatch());
          }
          Promise.all(promises).then(() => {
            resolve3();
          }).catch(reject);
        });
      }
      _flushOneBatch() {
        this._clearTimer();
        if (this._finishedSpans.length === 0) {
          return Promise.resolve();
        }
        return new Promise((resolve3, reject) => {
          const timer = setTimeout(() => {
            reject(new Error("Timeout"));
          }, this._exportTimeoutMillis);
          context.with(suppressTracing(context.active()), () => {
            let spans;
            if (this._finishedSpans.length <= this._maxExportBatchSize) {
              spans = this._finishedSpans;
              this._finishedSpans = [];
            } else {
              spans = this._finishedSpans.splice(0, this._maxExportBatchSize);
            }
            const doExport = () => this._exporter.export(spans, (result) => {
              clearTimeout(timer);
              this._metrics.finishSpans(spans.length, result.error);
              if (result.code === ExportResultCode.SUCCESS) {
                resolve3();
              } else {
                reject(result.error ?? new Error("BatchSpanProcessor: span export failed"));
              }
            });
            let pendingResources = null;
            for (let i = 0, len = spans.length; i < len; i++) {
              const span = spans[i];
              if (span.resource.asyncAttributesPending && span.resource.waitForAsyncAttributes) {
                pendingResources ??= [];
                pendingResources.push(span.resource.waitForAsyncAttributes());
              }
            }
            if (pendingResources === null) {
              doExport();
            } else {
              Promise.all(pendingResources).then(doExport, (err) => {
                globalErrorHandler(err);
                reject(err);
              });
            }
          });
        });
      }
      _maybeStartTimer() {
        if (this._isExporting)
          return;
        const flush2 = () => {
          this._isExporting = true;
          this._flushOneBatch().finally(() => {
            this._isExporting = false;
            if (this._finishedSpans.length > 0) {
              this._clearTimer();
              this._maybeStartTimer();
            }
          }).catch((e) => {
            this._isExporting = false;
            globalErrorHandler(e);
          });
        };
        if (this._finishedSpans.length >= this._maxExportBatchSize) {
          return flush2();
        }
        if (this._timer !== void 0)
          return;
        this._timer = setTimeout(() => flush2(), this._scheduledDelayMillis);
        if (typeof this._timer !== "number") {
          this._timer.unref();
        }
      }
      _clearTimer() {
        if (this._timer !== void 0) {
          clearTimeout(this._timer);
          this._timer = void 0;
        }
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/platform/node/export/BatchSpanProcessor.js
var BatchSpanProcessor;
var init_BatchSpanProcessor = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/platform/node/export/BatchSpanProcessor.js"() {
    init_BatchSpanProcessorBase();
    BatchSpanProcessor = class extends BatchSpanProcessorBase {
      onShutdown() {
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/platform/node/RandomIdGenerator.js
function getIdGenerator(bytes) {
  return function generateId() {
    for (let i = 0; i < bytes / 4; i++) {
      SHARED_BUFFER.writeUInt32BE(Math.random() * 2 ** 32 >>> 0, i * 4);
    }
    for (let i = 0; i < bytes; i++) {
      if (SHARED_BUFFER[i] > 0) {
        break;
      } else if (i === bytes - 1) {
        SHARED_BUFFER[bytes - 1] = 1;
      }
    }
    return SHARED_BUFFER.toString("hex", 0, bytes);
  };
}
var SPAN_ID_BYTES, TRACE_ID_BYTES, RandomIdGenerator, SHARED_BUFFER;
var init_RandomIdGenerator = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/platform/node/RandomIdGenerator.js"() {
    SPAN_ID_BYTES = 8;
    TRACE_ID_BYTES = 16;
    RandomIdGenerator = class {
      /**
       * Returns a random 16-byte trace ID formatted/encoded as a 32 lowercase hex
       * characters corresponding to 128 bits.
       */
      generateTraceId = getIdGenerator(TRACE_ID_BYTES);
      /**
       * Returns a random 8-byte span ID formatted/encoded as a 16 lowercase hex
       * characters corresponding to 64 bits.
       */
      generateSpanId = getIdGenerator(SPAN_ID_BYTES);
    };
    SHARED_BUFFER = Buffer.allocUnsafe(TRACE_ID_BYTES);
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/platform/node/index.js
var init_node2 = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/platform/node/index.js"() {
    init_BatchSpanProcessor();
    init_RandomIdGenerator();
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/platform/index.js
var init_platform2 = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/platform/index.js"() {
    init_node2();
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/TracerProvider.js
var ForceFlushState, TracerProvider;
var init_TracerProvider = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/TracerProvider.js"() {
    init_esm();
    init_esm4();
    init_Tracer();
    init_MultiSpanProcessor();
    init_ParentBasedSampler();
    init_AlwaysOnSampler();
    init_platform2();
    init_inspect();
    (function(ForceFlushState2) {
      ForceFlushState2[ForceFlushState2["resolved"] = 0] = "resolved";
      ForceFlushState2[ForceFlushState2["timeout"] = 1] = "timeout";
      ForceFlushState2[ForceFlushState2["error"] = 2] = "error";
      ForceFlushState2[ForceFlushState2["unresolved"] = 3] = "unresolved";
    })(ForceFlushState || (ForceFlushState = {}));
    TracerProvider = class {
      _resource;
      _activeSpanProcessor;
      _forceFlushTimeoutMillis;
      _tracerOptions;
      _tracers = /* @__PURE__ */ new Map();
      constructor(options = {}) {
        this._forceFlushTimeoutMillis = options.forceFlushTimeoutMillis ?? 3e4;
        this._resource = options.resource ?? defaultResource();
        const spanProcessors = options.spanProcessors ?? [];
        this._activeSpanProcessor = new MultiSpanProcessor(spanProcessors);
        this._tracerOptions = {
          resource: this._resource,
          sampler: options.sampler ?? new ParentBasedSampler({
            root: new AlwaysOnSampler()
          }),
          spanLimits: {
            attributeCountLimit: options.spanLimits?.attributeCountLimit ?? 128,
            attributeValueLengthLimit: options.spanLimits?.attributeValueLengthLimit ?? Infinity,
            eventCountLimit: options.spanLimits?.eventCountLimit ?? 128,
            linkCountLimit: options.spanLimits?.linkCountLimit ?? 128,
            attributePerEventCountLimit: options.spanLimits?.attributePerEventCountLimit ?? 128,
            attributePerLinkCountLimit: options.spanLimits?.attributePerLinkCountLimit ?? 128
          },
          idGenerator: options.idGenerator || new RandomIdGenerator(),
          spanProcessor: this._activeSpanProcessor,
          meterProvider: options.meterProvider ?? {
            getMeter() {
              return createNoopMeter();
            }
          }
        };
      }
      getTracer(name, version, options) {
        const key = `${name}@${version || ""}:${options?.schemaUrl || ""}`;
        if (!this._tracers.has(key)) {
          this._tracers.set(key, new Tracer({ name, version, schemaUrl: options?.schemaUrl }, this._tracerOptions));
        }
        return this._tracers.get(key);
      }
      forceFlush(options) {
        const timeout = options?.timeoutMillis ?? this._forceFlushTimeoutMillis;
        const promises = this._activeSpanProcessor["_spanProcessors"].map((spanProcessor) => {
          return new Promise((resolve3) => {
            let state;
            const timeoutInterval = setTimeout(() => {
              resolve3(new Error(`Span processor did not completed within timeout period of ${timeout} ms`));
              state = ForceFlushState.timeout;
            }, timeout);
            spanProcessor.forceFlush().then(() => {
              clearTimeout(timeoutInterval);
              if (state !== ForceFlushState.timeout) {
                state = ForceFlushState.resolved;
                resolve3(state);
              }
            }).catch((error) => {
              clearTimeout(timeoutInterval);
              state = ForceFlushState.error;
              resolve3(error);
            });
          });
        });
        return new Promise((resolve3, reject) => {
          Promise.all(promises).then((results) => {
            const errors = results.filter((result) => result !== ForceFlushState.resolved);
            if (errors.length > 0) {
              reject(errors);
            } else {
              resolve3();
            }
          }).catch((error) => reject([error]));
        });
      }
      shutdown() {
        return this._activeSpanProcessor.shutdown();
      }
      [inspectCustom](depth, options, inspect2) {
        const processors = this._activeSpanProcessor["_spanProcessors"];
        const payload = {
          resource: { attributes: settledResourceAttributes(this._resource) },
          tracers: Array.from(this._tracers.keys()),
          spanProcessors: processors.map((p) => p.constructor?.name ?? "SpanProcessor")
        };
        return formatInspect("TracerProvider", payload, depth, options, inspect2);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/export/SimpleSpanProcessor.js
var SimpleSpanProcessor;
var init_SimpleSpanProcessor = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/export/SimpleSpanProcessor.js"() {
    init_esm();
    init_esm3();
    init_SpanProcessorMetrics();
    init_semconv2();
    SimpleSpanProcessor = class {
      _exporter;
      _metrics;
      _shutdownOnce;
      _pendingExports;
      constructor(options) {
        this._exporter = options.exporter;
        this._shutdownOnce = new BindOnceFuture(this._shutdown, this);
        this._pendingExports = /* @__PURE__ */ new Set();
        const meter = options.selfObsMeterProvider ? options.selfObsMeterProvider.getMeter("@opentelemetry/sdk-trace") : createNoopMeter();
        this._metrics = new SpanProcessorMetrics(OTEL_COMPONENT_TYPE_VALUE_SIMPLE_SPAN_PROCESSOR, meter);
      }
      async forceFlush() {
        let pendingExportError;
        let pendingExportRejected = false;
        try {
          await Promise.all(Array.from(this._pendingExports));
        } catch (err) {
          pendingExportError = err;
          pendingExportRejected = true;
        }
        if (this._exporter.forceFlush) {
          await this._exporter.forceFlush();
        }
        if (pendingExportRejected) {
          throw pendingExportError;
        }
      }
      onStart(_span, _parentContext) {
      }
      onEnd(span) {
        if (this._shutdownOnce.isCalled) {
          return;
        }
        if ((span.spanContext().traceFlags & TraceFlags.SAMPLED) === 0) {
          return;
        }
        const pendingExport = this._doExport(span);
        this._pendingExports.add(pendingExport);
        void pendingExport.then(() => {
          this._pendingExports.delete(pendingExport);
        }, (err) => {
          globalErrorHandler(err);
          this._pendingExports.delete(pendingExport);
        });
      }
      async _doExport(span) {
        if (span.resource.asyncAttributesPending) {
          await span.resource.waitForAsyncAttributes?.();
        }
        const result = await internal._export(this._exporter, [span]);
        this._metrics.finishSpans(1, result.error);
        if (result.code !== ExportResultCode.SUCCESS) {
          throw result.error ?? new Error(`SimpleSpanProcessor: span export failed (status ${result})`);
        }
      }
      shutdown() {
        return this._shutdownOnce.call();
      }
      _shutdown() {
        this._metrics.shutdown();
        return this._exporter.shutdown();
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/sampler/TraceIdRatioBasedSampler.js
var TraceIdRatioBasedSampler;
var init_TraceIdRatioBasedSampler = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/sampler/TraceIdRatioBasedSampler.js"() {
    init_esm();
    init_Sampler();
    TraceIdRatioBasedSampler = class {
      _ratio;
      _upperBound;
      constructor(ratio = 0) {
        this._ratio = this._normalize(ratio);
        this._upperBound = this._ratio === 1 ? 4294967296 : Math.floor(this._ratio * 4294967295);
      }
      shouldSample(context2, traceId) {
        return {
          decision: isValidTraceId(traceId) && this._accumulate(traceId) < this._upperBound ? SamplingDecision2.RECORD_AND_SAMPLED : SamplingDecision2.NOT_RECORD
        };
      }
      toString() {
        return `TraceIdRatioBased{${this._ratio}}`;
      }
      _normalize(ratio) {
        if (typeof ratio !== "number" || isNaN(ratio))
          return 0;
        return ratio >= 1 ? 1 : ratio <= 0 ? 0 : ratio;
      }
      _accumulate(traceId) {
        let accumulation = 0;
        for (let i = 0; i < 32; i += 8) {
          let part = 0;
          for (let j = 0; j < 8; j++) {
            const c = traceId.charCodeAt(i + j);
            const v = c < 58 ? c - 48 : c < 71 ? c - 55 : c - 87;
            part = part << 4 | v;
          }
          accumulation = (accumulation ^ part) >>> 0;
        }
        return accumulation;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace/build/esm/index.js
var init_esm5 = __esm({
  "node_modules/@opentelemetry/sdk-trace/build/esm/index.js"() {
    init_TracerProvider();
    init_platform2();
    init_SimpleSpanProcessor();
    init_AlwaysOffSampler();
    init_AlwaysOnSampler();
    init_ParentBasedSampler();
    init_TraceIdRatioBasedSampler();
  }
});

// node_modules/@opentelemetry/sdk-trace-base/build/esm/config.js
function loadDefaultConfig() {
  return {
    sampler: buildSamplerFromEnv(),
    forceFlushTimeoutMillis: 3e4,
    generalLimits: {
      attributeValueLengthLimit: getNumberFromEnv("OTEL_ATTRIBUTE_VALUE_LENGTH_LIMIT") ?? Infinity,
      attributeCountLimit: getNumberFromEnv("OTEL_ATTRIBUTE_COUNT_LIMIT") ?? 128
    },
    spanLimits: {
      attributeValueLengthLimit: getNumberFromEnv("OTEL_SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT") ?? Infinity,
      attributeCountLimit: getNumberFromEnv("OTEL_SPAN_ATTRIBUTE_COUNT_LIMIT") ?? 128,
      linkCountLimit: getNumberFromEnv("OTEL_SPAN_LINK_COUNT_LIMIT") ?? 128,
      eventCountLimit: getNumberFromEnv("OTEL_SPAN_EVENT_COUNT_LIMIT") ?? 128,
      attributePerEventCountLimit: getNumberFromEnv("OTEL_SPAN_ATTRIBUTE_PER_EVENT_COUNT_LIMIT") ?? 128,
      attributePerLinkCountLimit: getNumberFromEnv("OTEL_SPAN_ATTRIBUTE_PER_LINK_COUNT_LIMIT") ?? 128
    }
  };
}
function buildSamplerFromEnv() {
  const sampler = getStringFromEnv("OTEL_TRACES_SAMPLER") ?? TracesSamplerValues.ParentBasedAlwaysOn;
  switch (sampler) {
    case TracesSamplerValues.AlwaysOn:
      return new AlwaysOnSampler();
    case TracesSamplerValues.AlwaysOff:
      return new AlwaysOffSampler();
    case TracesSamplerValues.ParentBasedAlwaysOn:
      return new ParentBasedSampler({
        root: new AlwaysOnSampler()
      });
    case TracesSamplerValues.ParentBasedAlwaysOff:
      return new ParentBasedSampler({
        root: new AlwaysOffSampler()
      });
    case TracesSamplerValues.TraceIdRatio:
      return new TraceIdRatioBasedSampler(getSamplerProbabilityFromEnv());
    case TracesSamplerValues.ParentBasedTraceIdRatio:
      return new ParentBasedSampler({
        root: new TraceIdRatioBasedSampler(getSamplerProbabilityFromEnv())
      });
    default:
      diag2.error(`OTEL_TRACES_SAMPLER value "${sampler}" invalid, defaulting to "${TracesSamplerValues.ParentBasedAlwaysOn}".`);
      return new ParentBasedSampler({
        root: new AlwaysOnSampler()
      });
  }
}
function getSamplerProbabilityFromEnv() {
  const probability = getNumberFromEnv("OTEL_TRACES_SAMPLER_ARG");
  if (probability == null) {
    diag2.error(`OTEL_TRACES_SAMPLER_ARG is blank, defaulting to ${DEFAULT_RATIO}.`);
    return DEFAULT_RATIO;
  }
  if (probability < 0 || probability > 1) {
    diag2.error(`OTEL_TRACES_SAMPLER_ARG=${probability} was given, but it is out of range ([0..1]), defaulting to ${DEFAULT_RATIO}.`);
    return DEFAULT_RATIO;
  }
  return probability;
}
var TracesSamplerValues, DEFAULT_RATIO;
var init_config = __esm({
  "node_modules/@opentelemetry/sdk-trace-base/build/esm/config.js"() {
    init_esm();
    init_esm3();
    init_esm5();
    (function(TracesSamplerValues2) {
      TracesSamplerValues2["AlwaysOff"] = "always_off";
      TracesSamplerValues2["AlwaysOn"] = "always_on";
      TracesSamplerValues2["ParentBasedAlwaysOff"] = "parentbased_always_off";
      TracesSamplerValues2["ParentBasedAlwaysOn"] = "parentbased_always_on";
      TracesSamplerValues2["ParentBasedTraceIdRatio"] = "parentbased_traceidratio";
      TracesSamplerValues2["TraceIdRatio"] = "traceidratio";
    })(TracesSamplerValues || (TracesSamplerValues = {}));
    DEFAULT_RATIO = 1;
  }
});

// node_modules/@opentelemetry/sdk-trace-base/build/esm/utility.js
function reconfigureLimits(userConfig) {
  const spanLimits = Object.assign({}, userConfig.spanLimits);
  spanLimits.attributeCountLimit = userConfig.spanLimits?.attributeCountLimit ?? userConfig.generalLimits?.attributeCountLimit ?? getNumberFromEnv("OTEL_SPAN_ATTRIBUTE_COUNT_LIMIT") ?? getNumberFromEnv("OTEL_ATTRIBUTE_COUNT_LIMIT") ?? DEFAULT_ATTRIBUTE_COUNT_LIMIT;
  spanLimits.attributeValueLengthLimit = userConfig.spanLimits?.attributeValueLengthLimit ?? userConfig.generalLimits?.attributeValueLengthLimit ?? getNumberFromEnv("OTEL_SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT") ?? getNumberFromEnv("OTEL_ATTRIBUTE_VALUE_LENGTH_LIMIT") ?? DEFAULT_ATTRIBUTE_VALUE_LENGTH_LIMIT;
  return Object.assign({}, userConfig, { spanLimits });
}
var DEFAULT_ATTRIBUTE_COUNT_LIMIT, DEFAULT_ATTRIBUTE_VALUE_LENGTH_LIMIT;
var init_utility = __esm({
  "node_modules/@opentelemetry/sdk-trace-base/build/esm/utility.js"() {
    init_esm3();
    DEFAULT_ATTRIBUTE_COUNT_LIMIT = 128;
    DEFAULT_ATTRIBUTE_VALUE_LENGTH_LIMIT = Infinity;
  }
});

// node_modules/@opentelemetry/sdk-trace-base/build/esm/BasicTracerProvider-shim.js
var BasicTracerProvider;
var init_BasicTracerProvider_shim = __esm({
  "node_modules/@opentelemetry/sdk-trace-base/build/esm/BasicTracerProvider-shim.js"() {
    init_esm3();
    init_config();
    init_utility();
    init_esm5();
    BasicTracerProvider = class extends TracerProvider {
      constructor(config = {}) {
        const mergedConfig = merge({}, loadDefaultConfig(), reconfigureLimits(config));
        delete mergedConfig.generalLimits;
        super(mergedConfig);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace-base/build/esm/BatchSpanProcessor-shim.js
var BatchSpanProcessor2;
var init_BatchSpanProcessor_shim = __esm({
  "node_modules/@opentelemetry/sdk-trace-base/build/esm/BatchSpanProcessor-shim.js"() {
    init_esm3();
    init_esm5();
    BatchSpanProcessor2 = class extends BatchSpanProcessor {
      constructor(exporter, config) {
        if (!config) {
          config = {};
        }
        const envFallbacks = [
          ["maxExportBatchSize", "OTEL_BSP_MAX_EXPORT_BATCH_SIZE"],
          ["maxQueueSize", "OTEL_BSP_MAX_QUEUE_SIZE"],
          ["scheduledDelayMillis", "OTEL_BSP_SCHEDULE_DELAY"],
          ["exportTimeoutMillis", "OTEL_BSP_EXPORT_TIMEOUT"]
        ];
        for (const [configName, envName] of envFallbacks) {
          if (config[configName] === void 0) {
            const envFallback = getNumberFromEnv(envName);
            if (envFallback !== void 0) {
              config[configName] = envFallback;
            }
          }
        }
        super({ exporter, ...config });
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace-base/build/esm/SimpleSpanProcessor-shim.js
var SimpleSpanProcessor2;
var init_SimpleSpanProcessor_shim = __esm({
  "node_modules/@opentelemetry/sdk-trace-base/build/esm/SimpleSpanProcessor-shim.js"() {
    init_esm5();
    SimpleSpanProcessor2 = class extends SimpleSpanProcessor {
      constructor(exporter) {
        super({ exporter });
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-trace-base/build/esm/index-shim.js
var init_index_shim = __esm({
  "node_modules/@opentelemetry/sdk-trace-base/build/esm/index-shim.js"() {
    init_BasicTracerProvider_shim();
    init_BatchSpanProcessor_shim();
    init_SimpleSpanProcessor_shim();
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/export/AggregationTemporality.js
var AggregationTemporality;
var init_AggregationTemporality = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/export/AggregationTemporality.js"() {
    (function(AggregationTemporality2) {
      AggregationTemporality2[AggregationTemporality2["DELTA"] = 0] = "DELTA";
      AggregationTemporality2[AggregationTemporality2["CUMULATIVE"] = 1] = "CUMULATIVE";
    })(AggregationTemporality || (AggregationTemporality = {}));
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/export/MetricData.js
var InstrumentType, DataPointType;
var init_MetricData = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/export/MetricData.js"() {
    (function(InstrumentType2) {
      InstrumentType2["COUNTER"] = "COUNTER";
      InstrumentType2["GAUGE"] = "GAUGE";
      InstrumentType2["HISTOGRAM"] = "HISTOGRAM";
      InstrumentType2["UP_DOWN_COUNTER"] = "UP_DOWN_COUNTER";
      InstrumentType2["OBSERVABLE_COUNTER"] = "OBSERVABLE_COUNTER";
      InstrumentType2["OBSERVABLE_GAUGE"] = "OBSERVABLE_GAUGE";
      InstrumentType2["OBSERVABLE_UP_DOWN_COUNTER"] = "OBSERVABLE_UP_DOWN_COUNTER";
    })(InstrumentType || (InstrumentType = {}));
    (function(DataPointType2) {
      DataPointType2[DataPointType2["HISTOGRAM"] = 0] = "HISTOGRAM";
      DataPointType2[DataPointType2["EXPONENTIAL_HISTOGRAM"] = 1] = "EXPONENTIAL_HISTOGRAM";
      DataPointType2[DataPointType2["GAUGE"] = 2] = "GAUGE";
      DataPointType2[DataPointType2["SUM"] = 3] = "SUM";
    })(DataPointType || (DataPointType = {}));
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/utils.js
function hashAttributes(attributes) {
  let keys = Object.keys(attributes);
  if (keys.length === 0)
    return "";
  keys = keys.sort();
  return JSON.stringify(keys.map((key) => [key, attributes[key]]));
}
function instrumentationScopeId(instrumentationScope) {
  return `${instrumentationScope.name}:${instrumentationScope.version ?? ""}:${instrumentationScope.schemaUrl ?? ""}`;
}
function callWithTimeout2(promise, timeout) {
  let timeoutHandle;
  const timeoutPromise = new Promise(function timeoutFunction(_resolve, reject) {
    timeoutHandle = setTimeout(function timeoutHandler() {
      reject(new TimeoutError2("Operation timed out."));
    }, timeout);
  });
  return Promise.race([promise, timeoutPromise]).then((result) => {
    clearTimeout(timeoutHandle);
    return result;
  }, (reason) => {
    clearTimeout(timeoutHandle);
    throw reason;
  });
}
function setEquals(lhs, rhs) {
  if (lhs.size !== rhs.size) {
    return false;
  }
  for (const item of lhs) {
    if (!rhs.has(item)) {
      return false;
    }
  }
  return true;
}
function binarySearchUB(arr, value) {
  let lo = 0;
  let hi = arr.length - 1;
  let ret = arr.length;
  while (hi >= lo) {
    const mid = lo + Math.trunc((hi - lo) / 2);
    if (arr[mid] < value) {
      lo = mid + 1;
    } else {
      ret = mid;
      hi = mid - 1;
    }
  }
  return ret;
}
function equalsCaseInsensitive(lhs, rhs) {
  return lhs.toLowerCase() === rhs.toLowerCase();
}
var TimeoutError2;
var init_utils4 = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/utils.js"() {
    TimeoutError2 = class _TimeoutError extends Error {
      constructor(message) {
        super(message);
        Object.setPrototypeOf(this, _TimeoutError.prototype);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/types.js
var AggregatorKind;
var init_types2 = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/types.js"() {
    (function(AggregatorKind2) {
      AggregatorKind2[AggregatorKind2["DROP"] = 0] = "DROP";
      AggregatorKind2[AggregatorKind2["SUM"] = 1] = "SUM";
      AggregatorKind2[AggregatorKind2["LAST_VALUE"] = 2] = "LAST_VALUE";
      AggregatorKind2[AggregatorKind2["HISTOGRAM"] = 3] = "HISTOGRAM";
      AggregatorKind2[AggregatorKind2["EXPONENTIAL_HISTOGRAM"] = 4] = "EXPONENTIAL_HISTOGRAM";
    })(AggregatorKind || (AggregatorKind = {}));
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/Drop.js
var DropAggregator;
var init_Drop = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/Drop.js"() {
    init_types2();
    DropAggregator = class {
      kind = AggregatorKind.DROP;
      createAccumulation() {
        return void 0;
      }
      merge(_previous, _delta) {
        return void 0;
      }
      diff(_previous, _current) {
        return void 0;
      }
      toMetricData(_descriptor, _aggregationTemporality, _accumulationByAttributes, _endTime) {
        return void 0;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/Histogram.js
function createNewEmptyCheckpoint(boundaries) {
  const counts = boundaries.map(() => 0);
  counts.push(0);
  return {
    buckets: {
      boundaries,
      counts
    },
    sum: 0,
    count: 0,
    hasMinMax: false,
    min: Infinity,
    max: -Infinity
  };
}
var HistogramAccumulation, HistogramAggregator;
var init_Histogram = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/Histogram.js"() {
    init_types2();
    init_MetricData();
    init_utils4();
    HistogramAccumulation = class {
      startTime;
      _boundaries;
      _recordMinMax;
      _current;
      constructor(startTime, boundaries, recordMinMax = true, current = createNewEmptyCheckpoint(boundaries)) {
        this.startTime = startTime;
        this._boundaries = boundaries;
        this._recordMinMax = recordMinMax;
        this._current = current;
      }
      record(value) {
        if (Number.isNaN(value)) {
          return;
        }
        this._current.count += 1;
        this._current.sum += value;
        if (this._recordMinMax) {
          this._current.min = Math.min(value, this._current.min);
          this._current.max = Math.max(value, this._current.max);
          this._current.hasMinMax = true;
        }
        const idx = binarySearchUB(this._boundaries, value);
        this._current.buckets.counts[idx] += 1;
      }
      setStartTime(startTime) {
        this.startTime = startTime;
      }
      toPointValue() {
        return this._current;
      }
    };
    HistogramAggregator = class {
      kind = AggregatorKind.HISTOGRAM;
      _boundaries;
      _recordMinMax;
      /**
       * @param _boundaries sorted upper bounds of recorded values.
       * @param _recordMinMax If set to true, min and max will be recorded. Otherwise, min and max will not be recorded.
       */
      constructor(boundaries, recordMinMax) {
        this._boundaries = boundaries;
        this._recordMinMax = recordMinMax;
      }
      createAccumulation(startTime) {
        return new HistogramAccumulation(startTime, this._boundaries, this._recordMinMax);
      }
      /**
       * Return the result of the merge of two histogram accumulations. As long as one Aggregator
       * instance produces all Accumulations with constant boundaries we don't need to worry about
       * merging accumulations with different boundaries.
       */
      merge(previous, delta) {
        const previousValue = previous.toPointValue();
        const deltaValue = delta.toPointValue();
        const previousCounts = previousValue.buckets.counts;
        const deltaCounts = deltaValue.buckets.counts;
        const mergedCounts = new Array(previousCounts.length);
        for (let idx = 0; idx < previousCounts.length; idx++) {
          mergedCounts[idx] = previousCounts[idx] + deltaCounts[idx];
        }
        let min = Infinity;
        let max = -Infinity;
        if (this._recordMinMax) {
          if (previousValue.hasMinMax && deltaValue.hasMinMax) {
            min = Math.min(previousValue.min, deltaValue.min);
            max = Math.max(previousValue.max, deltaValue.max);
          } else if (previousValue.hasMinMax) {
            min = previousValue.min;
            max = previousValue.max;
          } else if (deltaValue.hasMinMax) {
            min = deltaValue.min;
            max = deltaValue.max;
          }
        }
        return new HistogramAccumulation(previous.startTime, previousValue.buckets.boundaries, this._recordMinMax, {
          buckets: {
            boundaries: previousValue.buckets.boundaries,
            counts: mergedCounts
          },
          count: previousValue.count + deltaValue.count,
          sum: previousValue.sum + deltaValue.sum,
          hasMinMax: this._recordMinMax && (previousValue.hasMinMax || deltaValue.hasMinMax),
          min,
          max
        });
      }
      /**
       * Returns a new DELTA aggregation by comparing two cumulative measurements.
       */
      diff(previous, current) {
        const previousValue = previous.toPointValue();
        const currentValue = current.toPointValue();
        const previousCounts = previousValue.buckets.counts;
        const currentCounts = currentValue.buckets.counts;
        const diffedCounts = new Array(previousCounts.length);
        for (let idx = 0; idx < previousCounts.length; idx++) {
          diffedCounts[idx] = currentCounts[idx] - previousCounts[idx];
        }
        return new HistogramAccumulation(current.startTime, previousValue.buckets.boundaries, this._recordMinMax, {
          buckets: {
            boundaries: previousValue.buckets.boundaries,
            counts: diffedCounts
          },
          count: currentValue.count - previousValue.count,
          sum: currentValue.sum - previousValue.sum,
          hasMinMax: false,
          min: Infinity,
          max: -Infinity
        });
      }
      toMetricData(descriptor, aggregationTemporality, accumulationByAttributes, endTime) {
        return {
          descriptor,
          aggregationTemporality,
          dataPointType: DataPointType.HISTOGRAM,
          dataPoints: accumulationByAttributes.map(([attributes, accumulation]) => {
            const pointValue = accumulation.toPointValue();
            const allowsNegativeValues = descriptor.type === InstrumentType.GAUGE || descriptor.type === InstrumentType.UP_DOWN_COUNTER || descriptor.type === InstrumentType.OBSERVABLE_GAUGE || descriptor.type === InstrumentType.OBSERVABLE_UP_DOWN_COUNTER;
            return {
              attributes,
              startTime: accumulation.startTime,
              endTime,
              value: {
                min: pointValue.hasMinMax ? pointValue.min : void 0,
                max: pointValue.hasMinMax ? pointValue.max : void 0,
                sum: !allowsNegativeValues ? pointValue.sum : void 0,
                buckets: pointValue.buckets,
                count: pointValue.count
              }
            };
          })
        };
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/Buckets.js
var Buckets, BucketsBacking;
var init_Buckets = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/Buckets.js"() {
    Buckets = class _Buckets {
      backing;
      indexBase;
      indexStart;
      indexEnd;
      /**
       * The term index refers to the number of the exponential histogram bucket
       * used to determine its boundaries. The lower boundary of a bucket is
       * determined by base ** index and the upper boundary of a bucket is
       * determined by base ** (index + 1). index values are signed to account
       * for values less than or equal to 1.
       *
       * indexBase is the index of the 0th position in the
       * backing array, i.e., backing[0] is the count
       * in the bucket with index `indexBase`.
       *
       * indexStart is the smallest index value represented
       * in the backing array.
       *
       * indexEnd is the largest index value represented in
       * the backing array.
       */
      constructor(backing = new BucketsBacking(), indexBase = 0, indexStart = 0, indexEnd = 0) {
        this.backing = backing;
        this.indexBase = indexBase;
        this.indexStart = indexStart;
        this.indexEnd = indexEnd;
      }
      /**
       * Offset is the bucket index of the smallest entry in the counts array
       * @returns {number}
       */
      get offset() {
        return this.indexStart;
      }
      /**
       * Buckets is a view into the backing array.
       * @returns {number}
       */
      get length() {
        if (this.backing.length === 0) {
          return 0;
        }
        if (this.indexEnd === this.indexStart && this.at(0) === 0) {
          return 0;
        }
        return this.indexEnd - this.indexStart + 1;
      }
      /**
       * An array of counts, where count[i] carries the count
       * of the bucket at index (offset+i).  count[i] is the count of
       * values greater than base^(offset+i) and less than or equal to
       * base^(offset+i+1).
       * @returns {number} The logical counts based on the backing array
       */
      counts() {
        return Array.from({ length: this.length }, (_, i) => this.at(i));
      }
      /**
       * At returns the count of the bucket at a position in the logical
       * array of counts.
       * @param position
       * @returns {number}
       */
      at(position) {
        const bias = this.indexBase - this.indexStart;
        if (position < bias) {
          position += this.backing.length;
        }
        position -= bias;
        return this.backing.countAt(position);
      }
      /**
       * incrementBucket increments the backing array index by `increment`
       * @param bucketIndex
       * @param increment
       */
      incrementBucket(bucketIndex, increment) {
        this.backing.increment(bucketIndex, increment);
      }
      /**
       * decrementBucket decrements the backing array index by `decrement`
       * if decrement is greater than the current value, it's set to 0.
       * @param bucketIndex
       * @param decrement
       */
      decrementBucket(bucketIndex, decrement) {
        this.backing.decrement(bucketIndex, decrement);
      }
      /**
       * trim removes leading and / or trailing zero buckets (which can occur
       * after diffing two histos) and rotates the backing array so that the
       * smallest non-zero index is in the 0th position of the backing array
       */
      trim() {
        for (let i = 0; i < this.length; i++) {
          if (this.at(i) !== 0) {
            this.indexStart += i;
            break;
          } else if (i === this.length - 1) {
            this.indexStart = this.indexEnd = this.indexBase = 0;
            return;
          }
        }
        for (let i = this.length - 1; i >= 0; i--) {
          if (this.at(i) !== 0) {
            this.indexEnd -= this.length - i - 1;
            break;
          }
        }
        this._rotate();
      }
      /**
       * downscale first rotates, then collapses 2**`by`-to-1 buckets.
       * @param by
       */
      downscale(by) {
        this._rotate();
        const size = 1 + this.indexEnd - this.indexStart;
        const each = 1 << by;
        let inpos = 0;
        let outpos = 0;
        for (let pos = this.indexStart; pos <= this.indexEnd; ) {
          let mod = pos % each;
          if (mod < 0) {
            mod += each;
          }
          for (let i = mod; i < each && inpos < size; i++) {
            this._relocateBucket(outpos, inpos);
            inpos++;
            pos++;
          }
          outpos++;
        }
        this.indexStart >>= by;
        this.indexEnd >>= by;
        this.indexBase = this.indexStart;
      }
      /**
       * Clone returns a deep copy of Buckets
       * @returns {Buckets}
       */
      clone() {
        return new _Buckets(this.backing.clone(), this.indexBase, this.indexStart, this.indexEnd);
      }
      /**
       * _rotate shifts the backing array contents so that indexStart ==
       * indexBase to simplify the downscale logic.
       */
      _rotate() {
        const bias = this.indexBase - this.indexStart;
        if (bias === 0) {
          return;
        } else if (bias > 0) {
          this.backing.reverse(0, this.backing.length);
          this.backing.reverse(0, bias);
          this.backing.reverse(bias, this.backing.length);
        } else {
          this.backing.reverse(0, this.backing.length);
          this.backing.reverse(0, this.backing.length + bias);
        }
        this.indexBase = this.indexStart;
      }
      /**
       * _relocateBucket adds the count in counts[src] to counts[dest] and
       * resets count[src] to zero.
       */
      _relocateBucket(dest, src) {
        if (dest === src) {
          return;
        }
        this.incrementBucket(dest, this.backing.emptyBucket(src));
      }
    };
    BucketsBacking = class _BucketsBacking {
      _counts;
      constructor(counts = [0]) {
        this._counts = counts;
      }
      /**
       * length returns the physical size of the backing array, which
       * is >= buckets.length()
       */
      get length() {
        return this._counts.length;
      }
      /**
       * countAt returns the count in a specific bucket
       */
      countAt(pos) {
        return this._counts[pos];
      }
      /**
       * growTo grows a backing array and copies old entries
       * into their correct new positions.
       */
      growTo(newSize, oldPositiveLimit, newPositiveLimit) {
        const tmp = new Array(newSize).fill(0);
        tmp.splice(newPositiveLimit, this._counts.length - oldPositiveLimit, ...this._counts.slice(oldPositiveLimit));
        tmp.splice(0, oldPositiveLimit, ...this._counts.slice(0, oldPositiveLimit));
        this._counts = tmp;
      }
      /**
       * reverse the items in the backing array in the range [from, limit).
       */
      reverse(from, limit) {
        const num = Math.floor((from + limit) / 2) - from;
        for (let i = 0; i < num; i++) {
          const tmp = this._counts[from + i];
          this._counts[from + i] = this._counts[limit - i - 1];
          this._counts[limit - i - 1] = tmp;
        }
      }
      /**
       * emptyBucket empties the count from a bucket, for
       * moving into another.
       */
      emptyBucket(src) {
        const tmp = this._counts[src];
        this._counts[src] = 0;
        return tmp;
      }
      /**
       * increments a bucket by `increment`
       */
      increment(bucketIndex, increment) {
        this._counts[bucketIndex] += increment;
      }
      /**
       * decrements a bucket by `decrement`
       */
      decrement(bucketIndex, decrement) {
        if (this._counts[bucketIndex] >= decrement) {
          this._counts[bucketIndex] -= decrement;
        } else {
          this._counts[bucketIndex] = 0;
        }
      }
      /**
       * clone returns a deep copy of BucketsBacking
       */
      clone() {
        return new _BucketsBacking([...this._counts]);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/mapping/ieee754.js
function floatBits(value) {
  dv.setFloat64(0, value);
  return { hi: dv.getUint32(0), lo: dv.getUint32(4) };
}
function getNormalBase2(value) {
  const { hi } = floatBits(value);
  return ((hi & EXPONENT_MASK) >> 20) - EXPONENT_BIAS;
}
function isPowerOfTwo(value) {
  const { hi, lo } = floatBits(value);
  return (hi & SIGNIFICAND_MASK) === 0 && lo === 0;
}
var EXPONENT_MASK, SIGNIFICAND_MASK, EXPONENT_BIAS, MIN_NORMAL_EXPONENT, MAX_NORMAL_EXPONENT, MIN_VALUE, dv;
var init_ieee754 = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/mapping/ieee754.js"() {
    EXPONENT_MASK = 2146435072;
    SIGNIFICAND_MASK = 1048575;
    EXPONENT_BIAS = 1023;
    MIN_NORMAL_EXPONENT = -EXPONENT_BIAS + 1;
    MAX_NORMAL_EXPONENT = EXPONENT_BIAS;
    MIN_VALUE = Math.pow(2, -1022);
    dv = new DataView(new ArrayBuffer(8));
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/util.js
function ldexp(frac, exp) {
  if (frac === 0 || frac === Number.POSITIVE_INFINITY || frac === Number.NEGATIVE_INFINITY || Number.isNaN(frac)) {
    return frac;
  }
  return frac * Math.pow(2, exp);
}
function nextGreaterSquare(v) {
  v--;
  v |= v >> 1;
  v |= v >> 2;
  v |= v >> 4;
  v |= v >> 8;
  v |= v >> 16;
  v++;
  return v;
}
var init_util = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/util.js"() {
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/mapping/types.js
var MappingError;
var init_types3 = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/mapping/types.js"() {
    MappingError = class extends Error {
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/mapping/ExponentMapping.js
var ExponentMapping;
var init_ExponentMapping = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/mapping/ExponentMapping.js"() {
    init_ieee754();
    init_util();
    init_types3();
    ExponentMapping = class {
      _shift;
      constructor(scale) {
        this._shift = -scale;
      }
      /**
       * Maps positive floating point values to indexes corresponding to scale
       * @param value
       * @returns {number} index for provided value at the current scale
       */
      mapToIndex(value) {
        if (value < MIN_VALUE) {
          return this._minNormalLowerBoundaryIndex();
        }
        const exp = getNormalBase2(value);
        const correction = isPowerOfTwo(value) ? -1 : 0;
        return exp + correction >> this._shift;
      }
      /**
       * Returns the lower bucket boundary for the given index for scale
       *
       * @param index
       * @returns {number}
       */
      lowerBoundary(index) {
        const minIndex = this._minNormalLowerBoundaryIndex();
        if (index < minIndex) {
          throw new MappingError(`underflow: ${index} is < minimum lower boundary: ${minIndex}`);
        }
        const maxIndex = this._maxNormalLowerBoundaryIndex();
        if (index > maxIndex) {
          throw new MappingError(`overflow: ${index} is > maximum lower boundary: ${maxIndex}`);
        }
        return ldexp(1, index << this._shift);
      }
      /**
       * The scale used by this mapping
       * @returns {number}
       */
      get scale() {
        if (this._shift === 0) {
          return 0;
        }
        return -this._shift;
      }
      _minNormalLowerBoundaryIndex() {
        let index = MIN_NORMAL_EXPONENT >> this._shift;
        if (this._shift < 2) {
          index--;
        }
        return index;
      }
      _maxNormalLowerBoundaryIndex() {
        return MAX_NORMAL_EXPONENT >> this._shift;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/mapping/LogarithmMapping.js
var LogarithmMapping;
var init_LogarithmMapping = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/mapping/LogarithmMapping.js"() {
    init_ieee754();
    init_util();
    init_types3();
    LogarithmMapping = class {
      _scale;
      _scaleFactor;
      _inverseFactor;
      constructor(scale) {
        this._scale = scale;
        this._scaleFactor = ldexp(Math.LOG2E, scale);
        this._inverseFactor = ldexp(Math.LN2, -scale);
      }
      /**
       * Maps positive floating point values to indexes corresponding to scale
       * @param value
       * @returns {number} index for provided value at the current scale
       */
      mapToIndex(value) {
        if (value <= MIN_VALUE) {
          return this._minNormalLowerBoundaryIndex() - 1;
        }
        if (isPowerOfTwo(value)) {
          const exp = getNormalBase2(value);
          return (exp << this._scale) - 1;
        }
        const index = Math.floor(Math.log(value) * this._scaleFactor);
        const maxIndex = this._maxNormalLowerBoundaryIndex();
        if (index >= maxIndex) {
          return maxIndex;
        }
        return index;
      }
      /**
       * Returns the lower bucket boundary for the given index for scale
       *
       * @param index
       * @returns {number}
       */
      lowerBoundary(index) {
        const maxIndex = this._maxNormalLowerBoundaryIndex();
        if (index >= maxIndex) {
          if (index === maxIndex) {
            return 2 * Math.exp((index - (1 << this._scale)) / this._scaleFactor);
          }
          throw new MappingError(`overflow: ${index} is > maximum lower boundary: ${maxIndex}`);
        }
        const minIndex = this._minNormalLowerBoundaryIndex();
        if (index <= minIndex) {
          if (index === minIndex) {
            return MIN_VALUE;
          } else if (index === minIndex - 1) {
            return Math.exp((index + (1 << this._scale)) / this._scaleFactor) / 2;
          }
          throw new MappingError(`overflow: ${index} is < minimum lower boundary: ${minIndex}`);
        }
        return Math.exp(index * this._inverseFactor);
      }
      /**
       * The scale used by this mapping
       * @returns {number}
       */
      get scale() {
        return this._scale;
      }
      _minNormalLowerBoundaryIndex() {
        return MIN_NORMAL_EXPONENT << this._scale;
      }
      _maxNormalLowerBoundaryIndex() {
        return (MAX_NORMAL_EXPONENT + 1 << this._scale) - 1;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/mapping/getMapping.js
function getMapping(scale) {
  if (scale > MAX_SCALE || scale < MIN_SCALE) {
    throw new MappingError(`expected scale >= ${MIN_SCALE} && <= ${MAX_SCALE}, got: ${scale}`);
  }
  return PREBUILT_MAPPINGS[scale + 10];
}
var MIN_SCALE, MAX_SCALE, PREBUILT_MAPPINGS;
var init_getMapping = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/exponential-histogram/mapping/getMapping.js"() {
    init_ExponentMapping();
    init_LogarithmMapping();
    init_types3();
    MIN_SCALE = -10;
    MAX_SCALE = 20;
    PREBUILT_MAPPINGS = Array.from({ length: 31 }, (_, i) => {
      if (i > 10) {
        return new LogarithmMapping(i - 10);
      }
      return new ExponentMapping(i - 10);
    });
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/ExponentialHistogram.js
var HighLow, MAX_SCALE2, DEFAULT_MAX_SIZE, MIN_MAX_SIZE, ExponentialHistogramAccumulation, ExponentialHistogramAggregator;
var init_ExponentialHistogram = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/ExponentialHistogram.js"() {
    init_types2();
    init_MetricData();
    init_esm();
    init_Buckets();
    init_getMapping();
    init_util();
    HighLow = class _HighLow {
      static combine(h1, h2) {
        return new _HighLow(Math.min(h1.low, h2.low), Math.max(h1.high, h2.high));
      }
      low;
      high;
      constructor(low, high) {
        this.low = low;
        this.high = high;
      }
    };
    MAX_SCALE2 = 20;
    DEFAULT_MAX_SIZE = 160;
    MIN_MAX_SIZE = 2;
    ExponentialHistogramAccumulation = class _ExponentialHistogramAccumulation {
      startTime;
      _maxSize;
      _recordMinMax;
      _sum;
      _count;
      _zeroCount;
      _min;
      _max;
      _positive;
      _negative;
      _mapping;
      constructor(startTime, maxSize = DEFAULT_MAX_SIZE, recordMinMax = true, sum = 0, count = 0, zeroCount = 0, min = Number.POSITIVE_INFINITY, max = Number.NEGATIVE_INFINITY, positive = new Buckets(), negative = new Buckets(), mapping = getMapping(MAX_SCALE2)) {
        this.startTime = startTime;
        this._maxSize = maxSize;
        this._recordMinMax = recordMinMax;
        this._sum = sum;
        this._count = count;
        this._zeroCount = zeroCount;
        this._min = min;
        this._max = max;
        this._positive = positive;
        this._negative = negative;
        this._mapping = mapping;
        if (this._maxSize < MIN_MAX_SIZE) {
          diag2.warn(`Exponential Histogram Max Size set to ${this._maxSize},                 changing to the minimum size of: ${MIN_MAX_SIZE}`);
          this._maxSize = MIN_MAX_SIZE;
        }
      }
      /**
       * record updates a histogram with a single count
       * @param {Number} value
       */
      record(value) {
        this.updateByIncrement(value, 1);
      }
      /**
       * Sets the start time for this accumulation
       * @param {HrTime} startTime
       */
      setStartTime(startTime) {
        this.startTime = startTime;
      }
      /**
       * Returns the datapoint representation of this accumulation
       * @param {HrTime} startTime
       */
      toPointValue() {
        return {
          hasMinMax: this._recordMinMax,
          min: this.min,
          max: this.max,
          sum: this.sum,
          positive: {
            offset: this.positive.offset,
            bucketCounts: this.positive.counts()
          },
          negative: {
            offset: this.negative.offset,
            bucketCounts: this.negative.counts()
          },
          count: this.count,
          scale: this.scale,
          zeroCount: this.zeroCount
        };
      }
      /**
       * @returns {Number} The sum of values recorded by this accumulation
       */
      get sum() {
        return this._sum;
      }
      /**
       * @returns {Number} The minimum value recorded by this accumulation
       */
      get min() {
        return this._min;
      }
      /**
       * @returns {Number} The maximum value recorded by this accumulation
       */
      get max() {
        return this._max;
      }
      /**
       * @returns {Number} The count of values recorded by this accumulation
       */
      get count() {
        return this._count;
      }
      /**
       * @returns {Number} The number of 0 values recorded by this accumulation
       */
      get zeroCount() {
        return this._zeroCount;
      }
      /**
       * @returns {Number} The scale used by this accumulation
       */
      get scale() {
        if (this._count === this._zeroCount) {
          return 0;
        }
        return this._mapping.scale;
      }
      /**
       * positive holds the positive values
       * @returns {Buckets}
       */
      get positive() {
        return this._positive;
      }
      /**
       * negative holds the negative values by their absolute value
       * @returns {Buckets}
       */
      get negative() {
        return this._negative;
      }
      /**
       * updateByIncr supports updating a histogram with a non-negative
       * increment.
       * @param value
       * @param increment
       */
      updateByIncrement(value, increment) {
        if (!Number.isFinite(value)) {
          return;
        }
        if (value > this._max) {
          this._max = value;
        }
        if (value < this._min) {
          this._min = value;
        }
        this._count += increment;
        if (value === 0) {
          this._zeroCount += increment;
          return;
        }
        this._sum += value * increment;
        if (value > 0) {
          this._updateBuckets(this._positive, value, increment);
        } else {
          this._updateBuckets(this._negative, -value, increment);
        }
      }
      /**
       * merge combines data from previous value into self
       * @param {ExponentialHistogramAccumulation} previous
       */
      merge(previous) {
        if (this._count === 0) {
          this._min = previous.min;
          this._max = previous.max;
        } else if (previous.count !== 0) {
          if (previous.min < this.min) {
            this._min = previous.min;
          }
          if (previous.max > this.max) {
            this._max = previous.max;
          }
        }
        this.startTime = previous.startTime;
        this._sum += previous.sum;
        this._count += previous.count;
        this._zeroCount += previous.zeroCount;
        const minScale = this._minScale(previous);
        this._downscale(this.scale - minScale);
        this._mergeBuckets(this.positive, previous, previous.positive, minScale);
        this._mergeBuckets(this.negative, previous, previous.negative, minScale);
      }
      /**
       * diff subtracts other from self
       * @param {ExponentialHistogramAccumulation} other
       */
      diff(other) {
        this._min = Infinity;
        this._max = -Infinity;
        this._sum -= other.sum;
        this._count -= other.count;
        this._zeroCount -= other.zeroCount;
        const minScale = this._minScale(other);
        this._downscale(this.scale - minScale);
        this._diffBuckets(this.positive, other, other.positive, minScale);
        this._diffBuckets(this.negative, other, other.negative, minScale);
      }
      /**
       * clone returns a deep copy of self
       * @returns {ExponentialHistogramAccumulation}
       */
      clone() {
        return new _ExponentialHistogramAccumulation(this.startTime, this._maxSize, this._recordMinMax, this._sum, this._count, this._zeroCount, this._min, this._max, this.positive.clone(), this.negative.clone(), this._mapping);
      }
      /**
       * _updateBuckets maps the incoming value to a bucket index for the current
       * scale. If the bucket index is outside of the range of the backing array,
       * it will rescale the backing array and update the mapping for the new scale.
       */
      _updateBuckets(buckets, value, increment) {
        let index = this._mapping.mapToIndex(value);
        let rescalingNeeded = false;
        let high = 0;
        let low = 0;
        if (buckets.length === 0) {
          buckets.indexStart = index;
          buckets.indexEnd = buckets.indexStart;
          buckets.indexBase = buckets.indexStart;
        } else if (index < buckets.indexStart && buckets.indexEnd - index >= this._maxSize) {
          rescalingNeeded = true;
          low = index;
          high = buckets.indexEnd;
        } else if (index > buckets.indexEnd && index - buckets.indexStart >= this._maxSize) {
          rescalingNeeded = true;
          low = buckets.indexStart;
          high = index;
        }
        if (rescalingNeeded) {
          const change = this._changeScale(high, low);
          this._downscale(change);
          index = this._mapping.mapToIndex(value);
        }
        this._incrementIndexBy(buckets, index, increment);
      }
      /**
       * _incrementIndexBy increments the count of the bucket specified by `index`.
       * If the index is outside of the range [buckets.indexStart, buckets.indexEnd]
       * the boundaries of the backing array will be adjusted and more buckets will
       * be added if needed.
       */
      _incrementIndexBy(buckets, index, increment) {
        if (increment === 0) {
          return;
        }
        if (buckets.length === 0) {
          buckets.indexStart = buckets.indexEnd = buckets.indexBase = index;
        }
        if (index < buckets.indexStart) {
          const span = buckets.indexEnd - index;
          if (span >= buckets.backing.length) {
            this._grow(buckets, span + 1);
          }
          buckets.indexStart = index;
        } else if (index > buckets.indexEnd) {
          const span = index - buckets.indexStart;
          if (span >= buckets.backing.length) {
            this._grow(buckets, span + 1);
          }
          buckets.indexEnd = index;
        }
        let bucketIndex = index - buckets.indexBase;
        if (bucketIndex < 0) {
          bucketIndex += buckets.backing.length;
        }
        buckets.incrementBucket(bucketIndex, increment);
      }
      /**
       * grow resizes the backing array by doubling in size up to maxSize.
       * This extends the array with a bunch of zeros and copies the
       * existing counts to the same position.
       */
      _grow(buckets, needed) {
        const size = buckets.backing.length;
        const bias = buckets.indexBase - buckets.indexStart;
        const oldPositiveLimit = size - bias;
        let newSize = nextGreaterSquare(needed);
        if (newSize > this._maxSize) {
          newSize = this._maxSize;
        }
        const newPositiveLimit = newSize - bias;
        buckets.backing.growTo(newSize, oldPositiveLimit, newPositiveLimit);
      }
      /**
       * _changeScale computes how much downscaling is needed by shifting the
       * high and low values until they are separated by no more than size.
       */
      _changeScale(high, low) {
        let change = 0;
        while (high - low >= this._maxSize) {
          high >>= 1;
          low >>= 1;
          change++;
        }
        return change;
      }
      /**
       * _downscale subtracts `change` from the current mapping scale.
       */
      _downscale(change) {
        if (change === 0) {
          return;
        }
        if (change < 0) {
          throw new Error(`impossible change of scale: ${this.scale}`);
        }
        const newScale = this._mapping.scale - change;
        this._positive.downscale(change);
        this._negative.downscale(change);
        this._mapping = getMapping(newScale);
      }
      /**
       * _minScale is used by diff and merge to compute an ideal combined scale
       */
      _minScale(other) {
        const minScale = Math.min(this.scale, other.scale);
        const highLowPos = HighLow.combine(this._highLowAtScale(this.positive, this.scale, minScale), this._highLowAtScale(other.positive, other.scale, minScale));
        const highLowNeg = HighLow.combine(this._highLowAtScale(this.negative, this.scale, minScale), this._highLowAtScale(other.negative, other.scale, minScale));
        return Math.min(minScale - this._changeScale(highLowPos.high, highLowPos.low), minScale - this._changeScale(highLowNeg.high, highLowNeg.low));
      }
      /**
       * _highLowAtScale is used by diff and merge to compute an ideal combined scale.
       */
      _highLowAtScale(buckets, currentScale, newScale) {
        if (buckets.length === 0) {
          return new HighLow(0, -1);
        }
        const shift = currentScale - newScale;
        return new HighLow(buckets.indexStart >> shift, buckets.indexEnd >> shift);
      }
      /**
       * _mergeBuckets translates index values from another histogram and
       * adds the values into the corresponding buckets of this histogram.
       */
      _mergeBuckets(ours, other, theirs, scale) {
        const theirOffset = theirs.offset;
        const theirChange = other.scale - scale;
        for (let i = 0; i < theirs.length; i++) {
          this._incrementIndexBy(ours, theirOffset + i >> theirChange, theirs.at(i));
        }
      }
      /**
       * _diffBuckets translates index values from another histogram and
       * subtracts the values in the corresponding buckets of this histogram.
       */
      _diffBuckets(ours, other, theirs, scale) {
        const theirOffset = theirs.offset;
        const theirChange = other.scale - scale;
        for (let i = 0; i < theirs.length; i++) {
          const ourIndex = theirOffset + i >> theirChange;
          let bucketIndex = ourIndex - ours.indexBase;
          if (bucketIndex < 0) {
            bucketIndex += ours.backing.length;
          }
          ours.decrementBucket(bucketIndex, theirs.at(i));
        }
        ours.trim();
      }
    };
    ExponentialHistogramAggregator = class {
      kind = AggregatorKind.EXPONENTIAL_HISTOGRAM;
      _maxSize;
      _recordMinMax;
      /**
       * @param _maxSize Maximum number of buckets for each of the positive
       *    and negative ranges, exclusive of the zero-bucket.
       * @param _recordMinMax If set to true, min and max will be recorded.
       *    Otherwise, min and max will not be recorded.
       */
      constructor(maxSize, recordMinMax) {
        this._maxSize = maxSize;
        this._recordMinMax = recordMinMax;
      }
      createAccumulation(startTime) {
        return new ExponentialHistogramAccumulation(startTime, this._maxSize, this._recordMinMax);
      }
      /**
       * Return the result of the merge of two exponential histogram accumulations.
       */
      merge(previous, delta) {
        const result = delta.clone();
        result.merge(previous);
        return result;
      }
      /**
       * Returns a new DELTA aggregation by comparing two cumulative measurements.
       */
      diff(previous, current) {
        const result = current.clone();
        result.diff(previous);
        return result;
      }
      toMetricData(descriptor, aggregationTemporality, accumulationByAttributes, endTime) {
        return {
          descriptor,
          aggregationTemporality,
          dataPointType: DataPointType.EXPONENTIAL_HISTOGRAM,
          dataPoints: accumulationByAttributes.map(([attributes, accumulation]) => {
            const pointValue = accumulation.toPointValue();
            const allowsNegativeValues = descriptor.type === InstrumentType.GAUGE || descriptor.type === InstrumentType.UP_DOWN_COUNTER || descriptor.type === InstrumentType.OBSERVABLE_GAUGE || descriptor.type === InstrumentType.OBSERVABLE_UP_DOWN_COUNTER;
            return {
              attributes,
              startTime: accumulation.startTime,
              endTime,
              value: {
                min: pointValue.hasMinMax ? pointValue.min : void 0,
                max: pointValue.hasMinMax ? pointValue.max : void 0,
                sum: !allowsNegativeValues ? pointValue.sum : void 0,
                positive: {
                  offset: pointValue.positive.offset,
                  bucketCounts: pointValue.positive.bucketCounts
                },
                negative: {
                  offset: pointValue.negative.offset,
                  bucketCounts: pointValue.negative.bucketCounts
                },
                count: pointValue.count,
                scale: pointValue.scale,
                zeroCount: pointValue.zeroCount
              }
            };
          })
        };
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/LastValue.js
var LastValueAccumulation, LastValueAggregator;
var init_LastValue = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/LastValue.js"() {
    init_types2();
    init_esm3();
    init_MetricData();
    LastValueAccumulation = class {
      startTime;
      _current;
      sampleTime;
      constructor(startTime, current = 0, sampleTime = [0, 0]) {
        this.startTime = startTime;
        this._current = current;
        this.sampleTime = sampleTime;
      }
      record(value) {
        this._current = value;
        this.sampleTime = millisToHrTime(Date.now());
      }
      setStartTime(startTime) {
        this.startTime = startTime;
      }
      toPointValue() {
        return this._current;
      }
    };
    LastValueAggregator = class {
      kind = AggregatorKind.LAST_VALUE;
      createAccumulation(startTime) {
        return new LastValueAccumulation(startTime);
      }
      /**
       * Returns the result of the merge of the given accumulations.
       *
       * Return the newly captured (delta) accumulation for LastValueAggregator.
       */
      merge(previous, delta) {
        const latestAccumulation = hrTimeToMicroseconds(delta.sampleTime) >= hrTimeToMicroseconds(previous.sampleTime) ? delta : previous;
        return new LastValueAccumulation(previous.startTime, latestAccumulation.toPointValue(), latestAccumulation.sampleTime);
      }
      /**
       * Returns a new DELTA aggregation by comparing two cumulative measurements.
       *
       * A delta aggregation is not meaningful to LastValueAggregator, just return
       * the newly captured (delta) accumulation for LastValueAggregator.
       */
      diff(previous, current) {
        const latestAccumulation = hrTimeToMicroseconds(current.sampleTime) >= hrTimeToMicroseconds(previous.sampleTime) ? current : previous;
        return new LastValueAccumulation(current.startTime, latestAccumulation.toPointValue(), latestAccumulation.sampleTime);
      }
      toMetricData(descriptor, aggregationTemporality, accumulationByAttributes, endTime) {
        return {
          descriptor,
          aggregationTemporality,
          dataPointType: DataPointType.GAUGE,
          dataPoints: accumulationByAttributes.map(([attributes, accumulation]) => {
            return {
              attributes,
              startTime: accumulation.startTime,
              endTime,
              value: accumulation.toPointValue()
            };
          })
        };
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/Sum.js
var SumAccumulation, SumAggregator;
var init_Sum = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/Sum.js"() {
    init_types2();
    init_MetricData();
    SumAccumulation = class {
      startTime;
      monotonic;
      _current;
      reset;
      constructor(startTime, monotonic, current = 0, reset = false) {
        this.startTime = startTime;
        this.monotonic = monotonic;
        this._current = current;
        this.reset = reset;
      }
      record(value) {
        if (this.monotonic && value < 0) {
          return;
        }
        this._current += value;
      }
      setStartTime(startTime) {
        this.startTime = startTime;
      }
      toPointValue() {
        return this._current;
      }
    };
    SumAggregator = class {
      kind = AggregatorKind.SUM;
      monotonic;
      constructor(monotonic) {
        this.monotonic = monotonic;
      }
      createAccumulation(startTime) {
        return new SumAccumulation(startTime, this.monotonic);
      }
      /**
       * Returns the result of the merge of the given accumulations.
       */
      merge(previous, delta) {
        const prevPv = previous.toPointValue();
        const deltaPv = delta.toPointValue();
        if (delta.reset) {
          return new SumAccumulation(delta.startTime, this.monotonic, deltaPv, delta.reset);
        }
        return new SumAccumulation(previous.startTime, this.monotonic, prevPv + deltaPv);
      }
      /**
       * Returns a new DELTA aggregation by comparing two cumulative measurements.
       */
      diff(previous, current) {
        const prevPv = previous.toPointValue();
        const currPv = current.toPointValue();
        if (this.monotonic && prevPv > currPv) {
          return new SumAccumulation(current.startTime, this.monotonic, currPv, true);
        }
        return new SumAccumulation(current.startTime, this.monotonic, currPv - prevPv);
      }
      toMetricData(descriptor, aggregationTemporality, accumulationByAttributes, endTime) {
        return {
          descriptor,
          aggregationTemporality,
          dataPointType: DataPointType.SUM,
          dataPoints: accumulationByAttributes.map(([attributes, accumulation]) => {
            return {
              attributes,
              startTime: accumulation.startTime,
              endTime,
              value: accumulation.toPointValue()
            };
          }),
          isMonotonic: this.monotonic
        };
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/index.js
var init_aggregator = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/aggregator/index.js"() {
    init_Drop();
    init_Histogram();
    init_ExponentialHistogram();
    init_LastValue();
    init_Sum();
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/view/Aggregation.js
var DropAggregation, SumAggregation, LastValueAggregation, HistogramAggregation, ExplicitBucketHistogramAggregation, ExponentialHistogramAggregation, DefaultAggregation, DROP_AGGREGATION, SUM_AGGREGATION, LAST_VALUE_AGGREGATION, HISTOGRAM_AGGREGATION, EXPONENTIAL_HISTOGRAM_AGGREGATION, DEFAULT_AGGREGATION;
var init_Aggregation = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/view/Aggregation.js"() {
    init_esm();
    init_aggregator();
    init_MetricData();
    DropAggregation = class _DropAggregation {
      static DEFAULT_INSTANCE = new DropAggregator();
      createAggregator(_instrument) {
        return _DropAggregation.DEFAULT_INSTANCE;
      }
    };
    SumAggregation = class _SumAggregation {
      static MONOTONIC_INSTANCE = new SumAggregator(true);
      static NON_MONOTONIC_INSTANCE = new SumAggregator(false);
      createAggregator(instrument) {
        switch (instrument.type) {
          case InstrumentType.COUNTER:
          case InstrumentType.OBSERVABLE_COUNTER:
          case InstrumentType.HISTOGRAM: {
            return _SumAggregation.MONOTONIC_INSTANCE;
          }
          default: {
            return _SumAggregation.NON_MONOTONIC_INSTANCE;
          }
        }
      }
    };
    LastValueAggregation = class _LastValueAggregation {
      static DEFAULT_INSTANCE = new LastValueAggregator();
      createAggregator(_instrument) {
        return _LastValueAggregation.DEFAULT_INSTANCE;
      }
    };
    HistogramAggregation = class _HistogramAggregation {
      static DEFAULT_INSTANCE = new HistogramAggregator([0, 5, 10, 25, 50, 75, 100, 250, 500, 750, 1e3, 2500, 5e3, 7500, 1e4], true);
      createAggregator(_instrument) {
        return _HistogramAggregation.DEFAULT_INSTANCE;
      }
    };
    ExplicitBucketHistogramAggregation = class {
      _boundaries;
      _recordMinMax;
      /**
       * @param boundaries the bucket boundaries of the histogram aggregation
       * @param _recordMinMax If set to true, min and max will be recorded. Otherwise, min and max will not be recorded.
       */
      constructor(boundaries, recordMinMax = true) {
        if (boundaries == null) {
          throw new Error("ExplicitBucketHistogramAggregation should be created with explicit boundaries, if a single bucket histogram is required, please pass an empty array");
        }
        boundaries = boundaries.concat();
        boundaries = boundaries.sort((a, b) => a - b);
        const minusInfinityIndex = boundaries.lastIndexOf(-Infinity);
        let infinityIndex = boundaries.indexOf(Infinity);
        if (infinityIndex === -1) {
          infinityIndex = void 0;
        }
        this._boundaries = boundaries.slice(minusInfinityIndex + 1, infinityIndex);
        this._recordMinMax = recordMinMax;
      }
      createAggregator(_instrument) {
        return new HistogramAggregator(this._boundaries, this._recordMinMax);
      }
    };
    ExponentialHistogramAggregation = class {
      _maxSize;
      _recordMinMax;
      constructor(maxSize = 160, recordMinMax = true) {
        this._maxSize = maxSize;
        this._recordMinMax = recordMinMax;
      }
      createAggregator(_instrument) {
        return new ExponentialHistogramAggregator(this._maxSize, this._recordMinMax);
      }
    };
    DefaultAggregation = class {
      _resolve(instrument) {
        switch (instrument.type) {
          case InstrumentType.COUNTER:
          case InstrumentType.UP_DOWN_COUNTER:
          case InstrumentType.OBSERVABLE_COUNTER:
          case InstrumentType.OBSERVABLE_UP_DOWN_COUNTER: {
            return SUM_AGGREGATION;
          }
          case InstrumentType.GAUGE:
          case InstrumentType.OBSERVABLE_GAUGE: {
            return LAST_VALUE_AGGREGATION;
          }
          case InstrumentType.HISTOGRAM: {
            if (instrument.advice.explicitBucketBoundaries) {
              return new ExplicitBucketHistogramAggregation(instrument.advice.explicitBucketBoundaries);
            }
            return HISTOGRAM_AGGREGATION;
          }
        }
        diag2.warn(`Unable to recognize instrument type: ${instrument.type}`);
        return DROP_AGGREGATION;
      }
      createAggregator(instrument) {
        return this._resolve(instrument).createAggregator(instrument);
      }
    };
    DROP_AGGREGATION = new DropAggregation();
    SUM_AGGREGATION = new SumAggregation();
    LAST_VALUE_AGGREGATION = new LastValueAggregation();
    HISTOGRAM_AGGREGATION = new HistogramAggregation();
    EXPONENTIAL_HISTOGRAM_AGGREGATION = new ExponentialHistogramAggregation();
    DEFAULT_AGGREGATION = new DefaultAggregation();
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/view/AggregationOption.js
function toAggregation(option) {
  switch (option.type) {
    case AggregationType.DEFAULT:
      return DEFAULT_AGGREGATION;
    case AggregationType.DROP:
      return DROP_AGGREGATION;
    case AggregationType.SUM:
      return SUM_AGGREGATION;
    case AggregationType.LAST_VALUE:
      return LAST_VALUE_AGGREGATION;
    case AggregationType.EXPONENTIAL_HISTOGRAM: {
      const expOption = option;
      return new ExponentialHistogramAggregation(expOption.options?.maxSize, expOption.options?.recordMinMax);
    }
    case AggregationType.EXPLICIT_BUCKET_HISTOGRAM: {
      const expOption = option;
      if (expOption.options == null) {
        return HISTOGRAM_AGGREGATION;
      } else {
        return new ExplicitBucketHistogramAggregation(expOption.options?.boundaries, expOption.options?.recordMinMax);
      }
    }
    default:
      throw new Error("Unsupported Aggregation");
  }
}
var AggregationType;
var init_AggregationOption = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/view/AggregationOption.js"() {
    init_Aggregation();
    (function(AggregationType2) {
      AggregationType2[AggregationType2["DEFAULT"] = 0] = "DEFAULT";
      AggregationType2[AggregationType2["DROP"] = 1] = "DROP";
      AggregationType2[AggregationType2["SUM"] = 2] = "SUM";
      AggregationType2[AggregationType2["LAST_VALUE"] = 3] = "LAST_VALUE";
      AggregationType2[AggregationType2["EXPLICIT_BUCKET_HISTOGRAM"] = 4] = "EXPLICIT_BUCKET_HISTOGRAM";
      AggregationType2[AggregationType2["EXPONENTIAL_HISTOGRAM"] = 5] = "EXPONENTIAL_HISTOGRAM";
    })(AggregationType || (AggregationType = {}));
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/export/AggregationSelector.js
var DEFAULT_AGGREGATION_SELECTOR, DEFAULT_AGGREGATION_TEMPORALITY_SELECTOR;
var init_AggregationSelector = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/export/AggregationSelector.js"() {
    init_AggregationTemporality();
    init_AggregationOption();
    DEFAULT_AGGREGATION_SELECTOR = (_instrumentType) => {
      return {
        type: AggregationType.DEFAULT
      };
    };
    DEFAULT_AGGREGATION_TEMPORALITY_SELECTOR = (_instrumentType) => AggregationTemporality.CUMULATIVE;
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/semconv.js
var ATTR_OTEL_COMPONENT_NAME2, ATTR_OTEL_COMPONENT_TYPE2, OTEL_COMPONENT_TYPE_VALUE_PERIODIC_METRIC_READER, METRIC_OTEL_SDK_METRIC_READER_COLLECTION_DURATION, ATTR_ERROR_TYPE2;
var init_semconv3 = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/semconv.js"() {
    ATTR_OTEL_COMPONENT_NAME2 = "otel.component.name";
    ATTR_OTEL_COMPONENT_TYPE2 = "otel.component.type";
    OTEL_COMPONENT_TYPE_VALUE_PERIODIC_METRIC_READER = "periodic_metric_reader";
    METRIC_OTEL_SDK_METRIC_READER_COLLECTION_DURATION = "otel.sdk.metric_reader.collection.duration";
    ATTR_ERROR_TYPE2 = "error.type";
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/export/MetricReaderMetrics.js
var componentCounter2, MetricReaderMetrics;
var init_MetricReaderMetrics = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/export/MetricReaderMetrics.js"() {
    init_semconv3();
    componentCounter2 = /* @__PURE__ */ new Map();
    MetricReaderMetrics = class {
      collectionDuration;
      standardAttrs;
      constructor(componentType, meter) {
        const counter = componentCounter2.get(componentType) ?? 0;
        componentCounter2.set(componentType, counter + 1);
        this.standardAttrs = {
          [ATTR_OTEL_COMPONENT_TYPE2]: componentType,
          [ATTR_OTEL_COMPONENT_NAME2]: `${componentType}/${counter}`
        };
        this.collectionDuration = meter.createHistogram(METRIC_OTEL_SDK_METRIC_READER_COLLECTION_DURATION, {
          unit: "s",
          description: "The duration of the collect operation of the metric reader.",
          advice: {
            explicitBucketBoundaries: []
          }
        });
      }
      recordCollection(durationSecs, error) {
        const attrs = error ? { ...this.standardAttrs, [ATTR_ERROR_TYPE2]: error } : this.standardAttrs;
        this.collectionDuration.record(durationSecs, attrs);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/version.js
var VERSION4;
var init_version4 = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/version.js"() {
    VERSION4 = "2.12.0";
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/export/MetricReader.js
var MetricReader;
var init_MetricReader = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/export/MetricReader.js"() {
    init_esm();
    init_utils4();
    init_AggregationSelector();
    init_MetricReaderMetrics();
    init_version4();
    init_esm3();
    MetricReader = class {
      // Tracks the shutdown state.
      // TODO: use BindOncePromise here once a new version of @opentelemetry/core is available.
      _shutdown = false;
      // Additional MetricProducers which will be combined with the SDK's output
      _metricProducers;
      // MetricProducer used by this instance which produces metrics from the SDK
      _sdkMetricProducer;
      // Metrics about the MetricReader itself
      _selfObsMetrics;
      _aggregationTemporalitySelector;
      _aggregationSelector;
      _cardinalitySelector;
      _otelComponentType;
      constructor(options) {
        this._aggregationSelector = options?.aggregationSelector ?? DEFAULT_AGGREGATION_SELECTOR;
        this._aggregationTemporalitySelector = options?.aggregationTemporalitySelector ?? DEFAULT_AGGREGATION_TEMPORALITY_SELECTOR;
        this._metricProducers = options?.metricProducers ?? [];
        this._cardinalitySelector = options?.cardinalitySelector;
        this._otelComponentType = options?.otelComponentType ?? this.constructor.name;
        this._selfObsMetrics = new MetricReaderMetrics(this._otelComponentType, createNoopMeter());
      }
      setMetricProducer(metricProducer) {
        if (this._sdkMetricProducer) {
          throw new Error("MetricReader can not be bound to a MeterProvider again.");
        }
        this._sdkMetricProducer = metricProducer;
        this.onInitialized();
      }
      _setSelfObsMeterProvider(meterProvider) {
        const meter = meterProvider.getMeter("@opentelemetry/sdk-metrics", VERSION4);
        this._selfObsMetrics = new MetricReaderMetrics(this._otelComponentType, meter);
      }
      selectAggregation(instrumentType) {
        return this._aggregationSelector(instrumentType);
      }
      selectAggregationTemporality(instrumentType) {
        return this._aggregationTemporalitySelector(instrumentType);
      }
      selectCardinalityLimit(instrumentType) {
        return this._cardinalitySelector ? this._cardinalitySelector(instrumentType) : 2e3;
      }
      /**
       * Handle once the SDK has initialized this {@link MetricReader}
       * Overriding this method is optional.
       */
      onInitialized() {
      }
      async collect(options) {
        if (this._sdkMetricProducer === void 0) {
          throw new Error("MetricReader is not bound to a MetricProducer");
        }
        if (this._shutdown) {
          throw new Error("MetricReader is shutdown");
        }
        const startTime = hrTime();
        const [sdkCollectionResults, ...additionalCollectionResults] = await Promise.all([
          this._sdkMetricProducer.collect({
            timeoutMillis: options?.timeoutMillis
          }),
          ...this._metricProducers.map((producer) => producer.collect({
            timeoutMillis: options?.timeoutMillis
          }))
        ]);
        const endTime = hrTime();
        const errors = sdkCollectionResults.errors.concat(additionalCollectionResults.flatMap((result) => result.errors));
        const collectDuration = hrTimeToSeconds(hrTimeDuration(startTime, endTime));
        this._selfObsMetrics.recordCollection(collectDuration, errors.length > 0 ? errors[0].name ?? "collect_error" : void 0);
        const resource = sdkCollectionResults.resourceMetrics.resource;
        const scopeMetrics = sdkCollectionResults.resourceMetrics.scopeMetrics.concat(additionalCollectionResults.flatMap((result) => result.resourceMetrics.scopeMetrics));
        return {
          resourceMetrics: {
            resource,
            scopeMetrics
          },
          errors
        };
      }
      async shutdown(options) {
        if (this._shutdown) {
          diag2.error("Cannot call shutdown twice.");
          return;
        }
        if (options?.timeoutMillis == null) {
          await this.onShutdown();
        } else {
          await callWithTimeout2(this.onShutdown(), options.timeoutMillis);
        }
        this._shutdown = true;
      }
      async forceFlush(options) {
        if (this._shutdown) {
          diag2.warn("Cannot forceFlush on already shutdown MetricReader.");
          return;
        }
        if (options?.timeoutMillis == null) {
          await this.onForceFlush();
          return;
        }
        await callWithTimeout2(this.onForceFlush(), options.timeoutMillis);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/export/MetricDataSplitter.js
function splitMetricData(resourceMetrics, maxExportBatchSize) {
  if (!Number.isInteger(maxExportBatchSize) || maxExportBatchSize <= 0) {
    throw new Error("maxExportBatchSize must be a positive integer");
  }
  const batches = [];
  let currentBatchPoints = 0;
  let currentScopeMetrics = [];
  function flush2() {
    if (currentScopeMetrics.length > 0) {
      batches.push({
        resource: resourceMetrics.resource,
        scopeMetrics: currentScopeMetrics
      });
      currentScopeMetrics = [];
      currentBatchPoints = 0;
    }
  }
  for (const scopeMetric of resourceMetrics.scopeMetrics) {
    let scopeMetricCopy = null;
    for (const metric of scopeMetric.metrics) {
      const dataPoints = metric.dataPoints;
      if (dataPoints.length === 0) {
        if (!scopeMetricCopy) {
          scopeMetricCopy = { scope: scopeMetric.scope, metrics: [] };
          currentScopeMetrics.push(scopeMetricCopy);
        }
        scopeMetricCopy.metrics.push(metric);
        continue;
      }
      let offset = 0;
      while (offset < dataPoints.length) {
        const spaceLeft = maxExportBatchSize - currentBatchPoints;
        const take = Math.min(spaceLeft, dataPoints.length - offset);
        if (!scopeMetricCopy) {
          scopeMetricCopy = { scope: scopeMetric.scope, metrics: [] };
          currentScopeMetrics.push(scopeMetricCopy);
        }
        const metricCopy = {
          ...metric,
          dataPoints: dataPoints.slice(offset, offset + take)
        };
        scopeMetricCopy.metrics.push(metricCopy);
        offset += take;
        currentBatchPoints += take;
        if (currentBatchPoints === maxExportBatchSize) {
          flush2();
          scopeMetricCopy = null;
        }
      }
    }
  }
  flush2();
  return batches;
}
var init_MetricDataSplitter = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/export/MetricDataSplitter.js"() {
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/export/PeriodicExportingMetricReader.js
var PeriodicExportingMetricReader;
var init_PeriodicExportingMetricReader = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/export/PeriodicExportingMetricReader.js"() {
    init_esm();
    init_esm3();
    init_MetricReader();
    init_utils4();
    init_MetricData();
    init_MetricDataSplitter();
    init_semconv3();
    PeriodicExportingMetricReader = class extends MetricReader {
      _interval;
      _exporter;
      _exportInterval;
      _exportTimeout;
      _maxExportBatchSize;
      _ongoingExportPromise = null;
      constructor(options) {
        const { exporter, exportIntervalMillis = 6e4, metricProducers, cardinalityLimits, maxExportBatchSize } = options;
        let { exportTimeoutMillis = 3e4 } = options;
        super({
          aggregationSelector: exporter.selectAggregation?.bind(exporter),
          aggregationTemporalitySelector: exporter.selectAggregationTemporality?.bind(exporter),
          otelComponentType: OTEL_COMPONENT_TYPE_VALUE_PERIODIC_METRIC_READER,
          metricProducers,
          cardinalitySelector: (instrumentType) => {
            const limits = {
              default: 2e3,
              ...cardinalityLimits
            };
            switch (instrumentType) {
              case InstrumentType.COUNTER:
                return limits.counter ?? limits.default;
              case InstrumentType.GAUGE:
                return limits.gauge ?? limits.default;
              case InstrumentType.HISTOGRAM:
                return limits.histogram ?? limits.default;
              case InstrumentType.OBSERVABLE_COUNTER:
                return limits.observableCounter ?? limits.default;
              case InstrumentType.OBSERVABLE_UP_DOWN_COUNTER:
                return limits.observableUpDownCounter ?? limits.default;
              case InstrumentType.OBSERVABLE_GAUGE:
                return limits.observableGauge ?? limits.default;
              case InstrumentType.UP_DOWN_COUNTER:
                return limits.upDownCounter ?? limits.default;
              default:
                return limits.default;
            }
          }
        });
        if (exportIntervalMillis <= 0) {
          throw Error("exportIntervalMillis must be greater than 0");
        }
        if (exportTimeoutMillis <= 0) {
          throw Error("exportTimeoutMillis must be greater than 0");
        }
        if (maxExportBatchSize !== void 0 && (!Number.isInteger(maxExportBatchSize) || maxExportBatchSize <= 0)) {
          throw Error("maxExportBatchSize must be a positive integer");
        }
        if (exportIntervalMillis < exportTimeoutMillis) {
          if ("exportIntervalMillis" in options && "exportTimeoutMillis" in options) {
            throw Error("exportIntervalMillis must be greater than or equal to exportTimeoutMillis");
          } else {
            diag2.info(`Timeout of ${exportTimeoutMillis} exceeds the interval of ${exportIntervalMillis}. Clamping timeout to interval duration.`);
            exportTimeoutMillis = exportIntervalMillis;
          }
        }
        this._exportInterval = exportIntervalMillis;
        this._exportTimeout = exportTimeoutMillis;
        this._exporter = exporter;
        this._maxExportBatchSize = maxExportBatchSize;
      }
      async _runOnce() {
        try {
          await this._doRun();
        } catch (err) {
          globalErrorHandler(err);
        }
      }
      async _doRun() {
        if (this._ongoingExportPromise) {
          diag2.debug("PeriodicExportingMetricReader: export already in progress, skipping");
          return;
        }
        const currentRun = async () => {
          const { resourceMetrics, errors } = await this.collect({
            timeoutMillis: this._exportTimeout
          });
          if (errors.length > 0) {
            diag2.error("PeriodicExportingMetricReader: metrics collection errors", ...errors);
          }
          if (resourceMetrics.resource.asyncAttributesPending) {
            try {
              await resourceMetrics.resource.waitForAsyncAttributes?.();
            } catch (e) {
              diag2.debug("Error while resolving async portion of resource: ", e);
              globalErrorHandler(e);
            }
          }
          if (resourceMetrics.scopeMetrics.length === 0) {
            return;
          }
          const batches = this._maxExportBatchSize ? splitMetricData(resourceMetrics, this._maxExportBatchSize) : [resourceMetrics];
          let anyErr = null;
          for (const batch of batches) {
            try {
              const result = await callWithTimeout2(internal._export(this._exporter, batch), this._exportTimeout);
              if (result.code !== ExportResultCode.SUCCESS) {
                const err = new Error(`PeriodicExportingMetricReader: metrics export failed (error ${result.error})`);
                anyErr = err;
              }
            } catch (e) {
              if (e instanceof TimeoutError2) {
                diag2.error(`PeriodicExportingMetricReader: metrics export timed out after ${this._exportTimeout}ms`);
                break;
              } else {
                diag2.error("PeriodicExportingMetricReader: metrics export threw error", e);
                anyErr = e instanceof Error ? e : new Error(String(e));
              }
            }
          }
          if (anyErr) {
            throw anyErr;
          }
        };
        this._ongoingExportPromise = currentRun();
        try {
          await this._ongoingExportPromise;
        } finally {
          this._ongoingExportPromise = null;
        }
      }
      onInitialized() {
        this._interval = setInterval(() => {
          void this._runOnce();
        }, this._exportInterval);
        if (typeof this._interval !== "number") {
          this._interval.unref();
        }
      }
      async onForceFlush() {
        await this._awaitOngoingExport();
        if (this._ongoingExportPromise) {
          await this._awaitOngoingExport();
        } else {
          await this._runOnce();
        }
        await this._exporter.forceFlush();
      }
      /**
       * Helper function to wait for an ongoing export to complete.
       * Errors are swallowed and handled by the original _runOnce().
       */
      async _awaitOngoingExport() {
        if (this._ongoingExportPromise) {
          diag2.debug("PeriodicExportingMetricReader: export already in progress, awaiting ongoing export");
          try {
            await this._ongoingExportPromise;
          } catch {
          }
        }
      }
      async onShutdown() {
        if (this._interval) {
          clearInterval(this._interval);
        }
        await this.onForceFlush();
        await this._exporter.shutdown();
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/view/ViewRegistry.js
var ViewRegistry;
var init_ViewRegistry = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/view/ViewRegistry.js"() {
    ViewRegistry = class {
      _registeredViews = [];
      addView(view) {
        this._registeredViews.push(view);
      }
      findViews(instrument, meter) {
        const views = this._registeredViews.filter((registeredView) => {
          return this._matchInstrument(registeredView.instrumentSelector, instrument) && this._matchMeter(registeredView.meterSelector, meter);
        });
        return views;
      }
      _matchInstrument(selector, instrument) {
        return (selector.getType() === void 0 || instrument.type === selector.getType()) && selector.getNameFilter().match(instrument.name) && selector.getUnitFilter().match(instrument.unit);
      }
      _matchMeter(selector, meter) {
        return selector.getNameFilter().match(meter.name) && (meter.version === void 0 || selector.getVersionFilter().match(meter.version)) && (meter.schemaUrl === void 0 || selector.getSchemaUrlFilter().match(meter.schemaUrl));
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/InstrumentDescriptor.js
function createInstrumentDescriptor(name, type, options) {
  if (!isValidName(name)) {
    diag2.warn(`Invalid metric name: "${name}". The metric name should be a ASCII string with a length no greater than 255 characters.`);
  }
  return {
    name,
    type,
    description: options?.description ?? "",
    unit: options?.unit ?? "",
    valueType: options?.valueType ?? ValueType.DOUBLE,
    advice: options?.advice ?? {}
  };
}
function createInstrumentDescriptorWithView(view, instrument) {
  return {
    name: view.name ?? instrument.name,
    description: view.description ?? instrument.description,
    type: instrument.type,
    unit: instrument.unit,
    valueType: instrument.valueType,
    advice: instrument.advice
  };
}
function isDescriptorCompatibleWith(descriptor, otherDescriptor) {
  return equalsCaseInsensitive(descriptor.name, otherDescriptor.name) && descriptor.unit === otherDescriptor.unit && descriptor.type === otherDescriptor.type && descriptor.valueType === otherDescriptor.valueType;
}
function isValidName(name) {
  return NAME_REGEXP.test(name);
}
var NAME_REGEXP;
var init_InstrumentDescriptor = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/InstrumentDescriptor.js"() {
    init_esm();
    init_utils4();
    NAME_REGEXP = /^[a-z][a-z0-9_.\-/]{0,254}$/i;
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/Instruments.js
function isObservableInstrument(it) {
  return it instanceof ObservableInstrument;
}
var SyncInstrument, UpDownCounterInstrument, CounterInstrument, GaugeInstrument, HistogramInstrument, ObservableInstrument, ObservableCounterInstrument, ObservableGaugeInstrument, ObservableUpDownCounterInstrument;
var init_Instruments = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/Instruments.js"() {
    init_esm();
    SyncInstrument = class {
      _writableMetricStorage;
      _descriptor;
      constructor(writableMetricStorage, descriptor) {
        this._writableMetricStorage = writableMetricStorage;
        this._descriptor = descriptor;
      }
      _record(value, attributes = {}, context2) {
        if (typeof value !== "number") {
          diag2.warn(`non-number value provided to metric ${this._descriptor.name}: ${value}`);
          return;
        }
        if (this._descriptor.valueType === ValueType.INT && !Number.isInteger(value)) {
          diag2.warn(`INT value type cannot accept a floating-point value for ${this._descriptor.name}, ignoring the fractional digits.`);
          value = Math.trunc(value);
          if (!Number.isInteger(value)) {
            return;
          }
        }
        this._writableMetricStorage.record(value, attributes, context2, Date.now());
      }
    };
    UpDownCounterInstrument = class extends SyncInstrument {
      /**
       * Increment value of counter by the input. Inputs may be negative.
       */
      add(value, attributes, ctx) {
        this._record(value, attributes, ctx);
      }
    };
    CounterInstrument = class extends SyncInstrument {
      /**
       * Increment value of counter by the input. Inputs may not be negative.
       */
      add(value, attributes, ctx) {
        if (value < 0) {
          diag2.warn(`negative value provided to counter ${this._descriptor.name}: ${value}`);
          return;
        }
        this._record(value, attributes, ctx);
      }
    };
    GaugeInstrument = class extends SyncInstrument {
      /**
       * Records a measurement.
       */
      record(value, attributes, ctx) {
        this._record(value, attributes, ctx);
      }
    };
    HistogramInstrument = class extends SyncInstrument {
      /**
       * Records a measurement. Value of the measurement must not be negative.
       */
      record(value, attributes, ctx) {
        if (value < 0) {
          diag2.warn(`negative value provided to histogram ${this._descriptor.name}: ${value}`);
          return;
        }
        this._record(value, attributes, ctx);
      }
    };
    ObservableInstrument = class {
      /** @internal */
      _metricStorages;
      /** @internal */
      _descriptor;
      _observableRegistry;
      constructor(descriptor, metricStorages, observableRegistry) {
        this._descriptor = descriptor;
        this._metricStorages = metricStorages;
        this._observableRegistry = observableRegistry;
      }
      /**
       * @see {Observable.addCallback}
       */
      addCallback(callback) {
        this._observableRegistry.addCallback(callback, this);
      }
      /**
       * @see {Observable.removeCallback}
       */
      removeCallback(callback) {
        this._observableRegistry.removeCallback(callback, this);
      }
    };
    ObservableCounterInstrument = class extends ObservableInstrument {
    };
    ObservableGaugeInstrument = class extends ObservableInstrument {
    };
    ObservableUpDownCounterInstrument = class extends ObservableInstrument {
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/Meter.js
var Meter;
var init_Meter = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/Meter.js"() {
    init_InstrumentDescriptor();
    init_Instruments();
    init_MetricData();
    Meter = class {
      _meterSharedState;
      constructor(meterSharedState) {
        this._meterSharedState = meterSharedState;
      }
      /**
       * Create a {@link Gauge} instrument.
       */
      createGauge(name, options) {
        const descriptor = createInstrumentDescriptor(name, InstrumentType.GAUGE, options);
        const storage = this._meterSharedState.registerMetricStorage(descriptor);
        return new GaugeInstrument(storage, descriptor);
      }
      /**
       * Create a {@link Histogram} instrument.
       */
      createHistogram(name, options) {
        const descriptor = createInstrumentDescriptor(name, InstrumentType.HISTOGRAM, options);
        const storage = this._meterSharedState.registerMetricStorage(descriptor);
        return new HistogramInstrument(storage, descriptor);
      }
      /**
       * Create a {@link Counter} instrument.
       */
      createCounter(name, options) {
        const descriptor = createInstrumentDescriptor(name, InstrumentType.COUNTER, options);
        const storage = this._meterSharedState.registerMetricStorage(descriptor);
        return new CounterInstrument(storage, descriptor);
      }
      /**
       * Create a {@link UpDownCounter} instrument.
       */
      createUpDownCounter(name, options) {
        const descriptor = createInstrumentDescriptor(name, InstrumentType.UP_DOWN_COUNTER, options);
        const storage = this._meterSharedState.registerMetricStorage(descriptor);
        return new UpDownCounterInstrument(storage, descriptor);
      }
      /**
       * Create a {@link ObservableGauge} instrument.
       */
      createObservableGauge(name, options) {
        const descriptor = createInstrumentDescriptor(name, InstrumentType.OBSERVABLE_GAUGE, options);
        const storages = this._meterSharedState.registerAsyncMetricStorage(descriptor);
        return new ObservableGaugeInstrument(descriptor, storages, this._meterSharedState.observableRegistry);
      }
      /**
       * Create a {@link ObservableCounter} instrument.
       */
      createObservableCounter(name, options) {
        const descriptor = createInstrumentDescriptor(name, InstrumentType.OBSERVABLE_COUNTER, options);
        const storages = this._meterSharedState.registerAsyncMetricStorage(descriptor);
        return new ObservableCounterInstrument(descriptor, storages, this._meterSharedState.observableRegistry);
      }
      /**
       * Create a {@link ObservableUpDownCounter} instrument.
       */
      createObservableUpDownCounter(name, options) {
        const descriptor = createInstrumentDescriptor(name, InstrumentType.OBSERVABLE_UP_DOWN_COUNTER, options);
        const storages = this._meterSharedState.registerAsyncMetricStorage(descriptor);
        return new ObservableUpDownCounterInstrument(descriptor, storages, this._meterSharedState.observableRegistry);
      }
      /**
       * @see {@link Meter.addBatchObservableCallback}
       */
      addBatchObservableCallback(callback, observables) {
        this._meterSharedState.observableRegistry.addBatchCallback(callback, observables);
      }
      /**
       * @see {@link Meter.removeBatchObservableCallback}
       */
      removeBatchObservableCallback(callback, observables) {
        this._meterSharedState.observableRegistry.removeBatchCallback(callback, observables);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/MetricStorage.js
var MetricStorage;
var init_MetricStorage = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/MetricStorage.js"() {
    init_InstrumentDescriptor();
    MetricStorage = class {
      _instrumentDescriptor;
      constructor(instrumentDescriptor) {
        this._instrumentDescriptor = instrumentDescriptor;
      }
      getInstrumentDescriptor() {
        return this._instrumentDescriptor;
      }
      updateDescription(description) {
        this._instrumentDescriptor = createInstrumentDescriptor(this._instrumentDescriptor.name, this._instrumentDescriptor.type, {
          description,
          valueType: this._instrumentDescriptor.valueType,
          unit: this._instrumentDescriptor.unit,
          advice: this._instrumentDescriptor.advice
        });
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/HashMap.js
var HashMap, AttributeHashMap;
var init_HashMap = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/HashMap.js"() {
    init_utils4();
    HashMap = class {
      _valueMap = /* @__PURE__ */ new Map();
      _keyMap = /* @__PURE__ */ new Map();
      _hash;
      constructor(hash) {
        this._hash = hash;
      }
      get(key, hashCode) {
        hashCode ??= this._hash(key);
        return this._valueMap.get(hashCode);
      }
      getOrDefault(key, defaultFactory) {
        const hash = this._hash(key);
        if (this._valueMap.has(hash)) {
          return this._valueMap.get(hash);
        }
        const val = defaultFactory();
        if (!this._keyMap.has(hash)) {
          this._keyMap.set(hash, key);
        }
        this._valueMap.set(hash, val);
        return val;
      }
      set(key, value, hashCode) {
        hashCode ??= this._hash(key);
        if (!this._keyMap.has(hashCode)) {
          this._keyMap.set(hashCode, key);
        }
        this._valueMap.set(hashCode, value);
      }
      has(key, hashCode) {
        hashCode ??= this._hash(key);
        return this._valueMap.has(hashCode);
      }
      *keys() {
        const keyIterator = this._keyMap.entries();
        let next = keyIterator.next();
        while (next.done !== true) {
          yield [next.value[1], next.value[0]];
          next = keyIterator.next();
        }
      }
      *entries() {
        const valueIterator = this._valueMap.entries();
        let next = valueIterator.next();
        while (next.done !== true) {
          yield [this._keyMap.get(next.value[0]), next.value[1], next.value[0]];
          next = valueIterator.next();
        }
      }
      get size() {
        return this._valueMap.size;
      }
    };
    AttributeHashMap = class extends HashMap {
      constructor() {
        super(hashAttributes);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/DeltaMetricProcessor.js
var DeltaMetricProcessor;
var init_DeltaMetricProcessor = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/DeltaMetricProcessor.js"() {
    init_esm3();
    init_utils4();
    init_HashMap();
    DeltaMetricProcessor = class {
      _activeCollectionStorage = new AttributeHashMap();
      // TODO: find a reasonable mean to clean the memo;
      // https://github.com/open-telemetry/opentelemetry-specification/pull/2208
      _cumulativeMemoStorage = new AttributeHashMap();
      _cardinalityLimit;
      _overflowAttributes = { "otel.metric.overflow": true };
      _overflowHashCode;
      _aggregator;
      constructor(aggregator, aggregationCardinalityLimit) {
        this._aggregator = aggregator;
        this._cardinalityLimit = (aggregationCardinalityLimit ?? 2e3) - 1;
        this._overflowHashCode = hashAttributes(this._overflowAttributes);
      }
      record(value, attributes, collectionTime) {
        let accumulation = this._activeCollectionStorage.get(attributes);
        if (!accumulation) {
          const hrTime2 = millisToHrTime(collectionTime);
          if (this._activeCollectionStorage.size >= this._cardinalityLimit) {
            const overflowAccumulation = this._activeCollectionStorage.getOrDefault(this._overflowAttributes, () => this._aggregator.createAccumulation(hrTime2));
            overflowAccumulation?.record(value);
            return;
          }
          accumulation = this._aggregator.createAccumulation(hrTime2);
          this._activeCollectionStorage.set(attributes, accumulation);
        }
        accumulation?.record(value);
      }
      batchCumulate(measurements, collectionTime) {
        for (const [originalAttributes, value, originalHashCode] of measurements.entries()) {
          let attributes = originalAttributes;
          let hashCode = originalHashCode;
          const accumulation = this._aggregator.createAccumulation(collectionTime);
          accumulation?.record(value);
          let delta = accumulation;
          if (this._cumulativeMemoStorage.has(attributes, hashCode)) {
            const previous = this._cumulativeMemoStorage.get(attributes, hashCode);
            delta = this._aggregator.diff(previous, accumulation);
          } else {
            if (this._cumulativeMemoStorage.size >= this._cardinalityLimit) {
              attributes = this._overflowAttributes;
              hashCode = this._overflowHashCode;
              if (this._cumulativeMemoStorage.has(attributes, hashCode)) {
                const previous = this._cumulativeMemoStorage.get(attributes, hashCode);
                delta = this._aggregator.diff(previous, accumulation);
              }
            }
          }
          if (this._activeCollectionStorage.has(attributes, hashCode)) {
            const active = this._activeCollectionStorage.get(attributes, hashCode);
            delta = this._aggregator.merge(active, delta);
          }
          this._cumulativeMemoStorage.set(attributes, accumulation, hashCode);
          this._activeCollectionStorage.set(attributes, delta, hashCode);
        }
      }
      /**
       * Returns a collection of delta metrics. Start time is the when first
       * time event collected.
       */
      collect() {
        const unreportedDelta = this._activeCollectionStorage;
        this._activeCollectionStorage = new AttributeHashMap();
        return unreportedDelta;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/TemporalMetricProcessor.js
function AttributesMapToAccumulationRecords(map) {
  return Array.from(map.entries());
}
var TemporalMetricProcessor;
var init_TemporalMetricProcessor = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/TemporalMetricProcessor.js"() {
    init_AggregationTemporality();
    init_HashMap();
    TemporalMetricProcessor = class _TemporalMetricProcessor {
      _aggregator;
      _unreportedAccumulations = /* @__PURE__ */ new Map();
      _reportHistory = /* @__PURE__ */ new Map();
      constructor(aggregator, collectorHandles) {
        this._aggregator = aggregator;
        collectorHandles.forEach((handle) => {
          this._unreportedAccumulations.set(handle, []);
        });
      }
      /**
       * Builds the {@link MetricData} streams to report against a specific MetricCollector.
       * @param collector The information of the MetricCollector.
       * @param collectors The registered collectors.
       * @param instrumentDescriptor The instrumentation descriptor that these metrics generated with.
       * @param currentAccumulations The current accumulation of metric data from instruments.
       * @param collectionTime The current collection timestamp.
       * @returns The {@link MetricData} points or `null`.
       */
      buildMetrics(collector, instrumentDescriptor, currentAccumulations, collectionTime) {
        this._stashAccumulations(currentAccumulations);
        const unreportedAccumulations = this._getMergedUnreportedAccumulations(collector);
        let result = unreportedAccumulations;
        let aggregationTemporality;
        if (this._reportHistory.has(collector)) {
          const last = this._reportHistory.get(collector);
          const lastCollectionTime = last.collectionTime;
          aggregationTemporality = last.aggregationTemporality;
          if (aggregationTemporality === AggregationTemporality.CUMULATIVE) {
            result = _TemporalMetricProcessor.merge(last.accumulations, unreportedAccumulations, this._aggregator);
          } else {
            result = _TemporalMetricProcessor.calibrateStartTime(last.accumulations, unreportedAccumulations, lastCollectionTime);
          }
        } else {
          aggregationTemporality = collector.selectAggregationTemporality(instrumentDescriptor.type);
        }
        this._reportHistory.set(collector, {
          accumulations: result,
          collectionTime,
          aggregationTemporality
        });
        const accumulationRecords = AttributesMapToAccumulationRecords(result);
        if (accumulationRecords.length === 0) {
          return void 0;
        }
        return this._aggregator.toMetricData(
          instrumentDescriptor,
          aggregationTemporality,
          accumulationRecords,
          /* endTime */
          collectionTime
        );
      }
      _stashAccumulations(currentAccumulation) {
        const registeredCollectors = this._unreportedAccumulations.keys();
        for (const collector of registeredCollectors) {
          let stash = this._unreportedAccumulations.get(collector);
          if (stash === void 0) {
            stash = [];
            this._unreportedAccumulations.set(collector, stash);
          }
          stash.push(currentAccumulation);
        }
      }
      _getMergedUnreportedAccumulations(collector) {
        let result = new AttributeHashMap();
        const unreportedList = this._unreportedAccumulations.get(collector);
        this._unreportedAccumulations.set(collector, []);
        if (unreportedList === void 0) {
          return result;
        }
        for (const it of unreportedList) {
          result = _TemporalMetricProcessor.merge(result, it, this._aggregator);
        }
        return result;
      }
      static merge(last, current, aggregator) {
        const result = last;
        const iterator = current.entries();
        let next = iterator.next();
        while (next.done !== true) {
          const [key, record, hash] = next.value;
          if (last.has(key, hash)) {
            const lastAccumulation = last.get(key, hash);
            const accumulation = aggregator.merge(lastAccumulation, record);
            result.set(key, accumulation, hash);
          } else {
            result.set(key, record, hash);
          }
          next = iterator.next();
        }
        return result;
      }
      /**
       * Calibrate the reported metric streams' startTime to lastCollectionTime. Leaves
       * the new stream to be the initial observation time unchanged.
       */
      static calibrateStartTime(last, current, lastCollectionTime) {
        for (const [key, hash] of last.keys()) {
          const currentAccumulation = current.get(key, hash);
          currentAccumulation?.setStartTime(lastCollectionTime);
        }
        return current;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/AsyncMetricStorage.js
var AsyncMetricStorage;
var init_AsyncMetricStorage = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/AsyncMetricStorage.js"() {
    init_MetricStorage();
    init_DeltaMetricProcessor();
    init_TemporalMetricProcessor();
    init_HashMap();
    AsyncMetricStorage = class extends MetricStorage {
      _aggregationCardinalityLimit;
      _deltaMetricStorage;
      _temporalMetricStorage;
      _attributesProcessor;
      constructor(_instrumentDescriptor, aggregator, attributesProcessor, collectorHandles, aggregationCardinalityLimit) {
        super(_instrumentDescriptor);
        this._aggregationCardinalityLimit = aggregationCardinalityLimit;
        this._deltaMetricStorage = new DeltaMetricProcessor(aggregator, this._aggregationCardinalityLimit);
        this._temporalMetricStorage = new TemporalMetricProcessor(aggregator, collectorHandles);
        this._attributesProcessor = attributesProcessor;
      }
      record(measurements, observationTime) {
        if (this._attributesProcessor === void 0) {
          this._deltaMetricStorage.batchCumulate(measurements, observationTime);
          return;
        }
        const processed = new AttributeHashMap();
        for (const [attributes, value] of measurements.entries()) {
          processed.set(this._attributesProcessor.process(attributes), value);
        }
        this._deltaMetricStorage.batchCumulate(processed, observationTime);
      }
      /**
       * Collects the metrics from this storage. The ObservableCallback is invoked
       * during the collection.
       *
       * Note: This is a stateful operation and may reset any interval-related
       * state for the MetricCollector.
       */
      collect(collector, collectionTime) {
        const accumulations = this._deltaMetricStorage.collect();
        return this._temporalMetricStorage.buildMetrics(collector, this._instrumentDescriptor, accumulations, collectionTime);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/view/RegistrationConflicts.js
function getIncompatibilityDetails(existing, otherDescriptor) {
  let incompatibility = "";
  if (existing.unit !== otherDescriptor.unit) {
    incompatibility += `	- Unit '${existing.unit}' does not match '${otherDescriptor.unit}'
`;
  }
  if (existing.type !== otherDescriptor.type) {
    incompatibility += `	- Type '${existing.type}' does not match '${otherDescriptor.type}'
`;
  }
  if (existing.valueType !== otherDescriptor.valueType) {
    incompatibility += `	- Value Type '${existing.valueType}' does not match '${otherDescriptor.valueType}'
`;
  }
  if (existing.description !== otherDescriptor.description) {
    incompatibility += `	- Description '${existing.description}' does not match '${otherDescriptor.description}'
`;
  }
  return incompatibility;
}
function getValueTypeConflictResolutionRecipe(existing, otherDescriptor) {
  return `	- use valueType '${existing.valueType}' on instrument creation or use an instrument name other than '${otherDescriptor.name}'`;
}
function getUnitConflictResolutionRecipe(existing, otherDescriptor) {
  return `	- use unit '${existing.unit}' on instrument creation or use an instrument name other than '${otherDescriptor.name}'`;
}
function getTypeConflictResolutionRecipe(existing, otherDescriptor) {
  const selector = {
    name: otherDescriptor.name,
    type: otherDescriptor.type,
    unit: otherDescriptor.unit
  };
  const selectorString = JSON.stringify(selector);
  return `	- create a new view with a name other than '${existing.name}' and InstrumentSelector '${selectorString}'`;
}
function getDescriptionResolutionRecipe(existing, otherDescriptor) {
  const selector = {
    name: otherDescriptor.name,
    type: otherDescriptor.type,
    unit: otherDescriptor.unit
  };
  const selectorString = JSON.stringify(selector);
  return `	- create a new view with a name other than '${existing.name}' and InstrumentSelector '${selectorString}'
    	- OR - create a new view with the name ${existing.name} and description '${existing.description}' and InstrumentSelector ${selectorString}
    	- OR - create a new view with the name ${otherDescriptor.name} and description '${existing.description}' and InstrumentSelector ${selectorString}`;
}
function getConflictResolutionRecipe(existing, otherDescriptor) {
  if (existing.valueType !== otherDescriptor.valueType) {
    return getValueTypeConflictResolutionRecipe(existing, otherDescriptor);
  }
  if (existing.unit !== otherDescriptor.unit) {
    return getUnitConflictResolutionRecipe(existing, otherDescriptor);
  }
  if (existing.type !== otherDescriptor.type) {
    return getTypeConflictResolutionRecipe(existing, otherDescriptor);
  }
  if (existing.description !== otherDescriptor.description) {
    return getDescriptionResolutionRecipe(existing, otherDescriptor);
  }
  return "";
}
var init_RegistrationConflicts = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/view/RegistrationConflicts.js"() {
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/MetricStorageRegistry.js
var MetricStorageRegistry;
var init_MetricStorageRegistry = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/MetricStorageRegistry.js"() {
    init_InstrumentDescriptor();
    init_esm();
    init_RegistrationConflicts();
    MetricStorageRegistry = class _MetricStorageRegistry {
      _sharedRegistry = /* @__PURE__ */ new Map();
      _perCollectorRegistry = /* @__PURE__ */ new Map();
      static create() {
        return new _MetricStorageRegistry();
      }
      getStorages(collector) {
        let storages = [];
        for (const metricStorages of this._sharedRegistry.values()) {
          storages = storages.concat(metricStorages);
        }
        const perCollectorStorages = this._perCollectorRegistry.get(collector);
        if (perCollectorStorages != null) {
          for (const metricStorages of perCollectorStorages.values()) {
            storages = storages.concat(metricStorages);
          }
        }
        return storages;
      }
      register(storage) {
        this._registerStorage(storage, this._sharedRegistry);
      }
      registerForCollector(collector, storage) {
        let storageMap = this._perCollectorRegistry.get(collector);
        if (storageMap == null) {
          storageMap = /* @__PURE__ */ new Map();
          this._perCollectorRegistry.set(collector, storageMap);
        }
        this._registerStorage(storage, storageMap);
      }
      findOrUpdateCompatibleStorage(expectedDescriptor) {
        const storages = this._sharedRegistry.get(expectedDescriptor.name);
        if (storages === void 0) {
          return null;
        }
        return this._findOrUpdateCompatibleStorage(expectedDescriptor, storages);
      }
      findOrUpdateCompatibleCollectorStorage(collector, expectedDescriptor) {
        const storageMap = this._perCollectorRegistry.get(collector);
        if (storageMap === void 0) {
          return null;
        }
        const storages = storageMap.get(expectedDescriptor.name);
        if (storages === void 0) {
          return null;
        }
        return this._findOrUpdateCompatibleStorage(expectedDescriptor, storages);
      }
      _registerStorage(storage, storageMap) {
        const descriptor = storage.getInstrumentDescriptor();
        const storages = storageMap.get(descriptor.name);
        if (storages === void 0) {
          storageMap.set(descriptor.name, [storage]);
          return;
        }
        storages.push(storage);
      }
      _findOrUpdateCompatibleStorage(expectedDescriptor, existingStorages) {
        let compatibleStorage = null;
        for (const existingStorage of existingStorages) {
          const existingDescriptor = existingStorage.getInstrumentDescriptor();
          if (isDescriptorCompatibleWith(existingDescriptor, expectedDescriptor)) {
            if (existingDescriptor.description !== expectedDescriptor.description) {
              if (expectedDescriptor.description.length > existingDescriptor.description.length) {
                existingStorage.updateDescription(expectedDescriptor.description);
              }
              diag2.warn("A view or instrument with the name ", expectedDescriptor.name, " has already been registered, but has a different description and is incompatible with another registered view.\n", "Details:\n", getIncompatibilityDetails(existingDescriptor, expectedDescriptor), "The longer description will be used.\nTo resolve the conflict:", getConflictResolutionRecipe(existingDescriptor, expectedDescriptor));
            }
            compatibleStorage = existingStorage;
          } else {
            diag2.warn("A view or instrument with the name ", expectedDescriptor.name, " has already been registered and is incompatible with another registered view.\n", "Details:\n", getIncompatibilityDetails(existingDescriptor, expectedDescriptor), "To resolve the conflict:\n", getConflictResolutionRecipe(existingDescriptor, expectedDescriptor));
          }
        }
        return compatibleStorage;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/MultiWritableMetricStorage.js
var MultiMetricStorage;
var init_MultiWritableMetricStorage = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/MultiWritableMetricStorage.js"() {
    init_esm();
    MultiMetricStorage = class {
      _backingStorages;
      hasAttributeProcessor;
      constructor(backingStorages) {
        this._backingStorages = backingStorages;
        this.hasAttributeProcessor = backingStorages.some((s) => s.hasAttributeProcessor);
      }
      record(value, attributes, context2, recordTime) {
        if (this.hasAttributeProcessor && context2 === void 0) {
          context2 = context.active();
        }
        const storages = this._backingStorages;
        for (let i = 0; i < storages.length; i++) {
          storages[i].record(value, attributes, context2, recordTime);
        }
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/ObservableResult.js
var ObservableResultImpl, BatchObservableResultImpl;
var init_ObservableResult = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/ObservableResult.js"() {
    init_esm();
    init_HashMap();
    init_Instruments();
    ObservableResultImpl = class {
      /**
       * @internal
       */
      _buffer = new AttributeHashMap();
      _instrumentName;
      _valueType;
      constructor(instrumentName, valueType) {
        this._instrumentName = instrumentName;
        this._valueType = valueType;
      }
      /**
       * Observe a measurement of the value associated with the given attributes.
       */
      observe(value, attributes = {}) {
        if (typeof value !== "number") {
          diag2.warn(`non-number value provided to metric ${this._instrumentName}: ${value}`);
          return;
        }
        if (this._valueType === ValueType.INT && !Number.isInteger(value)) {
          diag2.warn(`INT value type cannot accept a floating-point value for ${this._instrumentName}, ignoring the fractional digits.`);
          value = Math.trunc(value);
          if (!Number.isInteger(value)) {
            return;
          }
        }
        this._buffer.set(attributes, value);
      }
    };
    BatchObservableResultImpl = class {
      /**
       * @internal
       */
      _buffer = /* @__PURE__ */ new Map();
      /**
       * Observe a measurement of the value associated with the given attributes.
       */
      observe(metric, value, attributes = {}) {
        if (!isObservableInstrument(metric)) {
          return;
        }
        let map = this._buffer.get(metric);
        if (map == null) {
          map = new AttributeHashMap();
          this._buffer.set(metric, map);
        }
        if (typeof value !== "number") {
          diag2.warn(`non-number value provided to metric ${metric._descriptor.name}: ${value}`);
          return;
        }
        if (metric._descriptor.valueType === ValueType.INT && !Number.isInteger(value)) {
          diag2.warn(`INT value type cannot accept a floating-point value for ${metric._descriptor.name}, ignoring the fractional digits.`);
          value = Math.trunc(value);
          if (!Number.isInteger(value)) {
            return;
          }
        }
        map.set(attributes, value);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/ObservableRegistry.js
var ObservableRegistry;
var init_ObservableRegistry = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/ObservableRegistry.js"() {
    init_esm();
    init_Instruments();
    init_ObservableResult();
    init_utils4();
    ObservableRegistry = class {
      _callbacks = [];
      _batchCallbacks = [];
      addCallback(callback, instrument) {
        const idx = this._findCallback(callback, instrument);
        if (idx >= 0) {
          return;
        }
        this._callbacks.push({ callback, instrument });
      }
      removeCallback(callback, instrument) {
        const idx = this._findCallback(callback, instrument);
        if (idx < 0) {
          return;
        }
        this._callbacks.splice(idx, 1);
      }
      addBatchCallback(callback, instruments) {
        const observableInstruments = new Set(instruments.filter(isObservableInstrument));
        if (observableInstruments.size === 0) {
          diag2.error("BatchObservableCallback is not associated with valid instruments", instruments);
          return;
        }
        const idx = this._findBatchCallback(callback, observableInstruments);
        if (idx >= 0) {
          return;
        }
        this._batchCallbacks.push({ callback, instruments: observableInstruments });
      }
      removeBatchCallback(callback, instruments) {
        const observableInstruments = new Set(instruments.filter(isObservableInstrument));
        const idx = this._findBatchCallback(callback, observableInstruments);
        if (idx < 0) {
          return;
        }
        this._batchCallbacks.splice(idx, 1);
      }
      /**
       * @returns a promise of rejected reasons for invoking callbacks.
       */
      async observe(collectionTime, timeoutMillis) {
        const callbackFutures = this._observeCallbacks(collectionTime, timeoutMillis);
        const batchCallbackFutures = this._observeBatchCallbacks(collectionTime, timeoutMillis);
        const results = await Promise.allSettled([
          ...callbackFutures,
          ...batchCallbackFutures
        ]);
        const rejections = results.filter((result) => result.status === "rejected").map((result) => result.reason);
        return rejections;
      }
      _observeCallbacks(observationTime, timeoutMillis) {
        return this._callbacks.map(async ({ callback, instrument }) => {
          const observableResult = new ObservableResultImpl(instrument._descriptor.name, instrument._descriptor.valueType);
          let callPromise = Promise.resolve(callback(observableResult));
          if (timeoutMillis != null) {
            callPromise = callWithTimeout2(callPromise, timeoutMillis);
          }
          await callPromise;
          instrument._metricStorages.forEach((metricStorage) => {
            metricStorage.record(observableResult._buffer, observationTime);
          });
        });
      }
      _observeBatchCallbacks(observationTime, timeoutMillis) {
        return this._batchCallbacks.map(async ({ callback, instruments }) => {
          const observableResult = new BatchObservableResultImpl();
          let callPromise = Promise.resolve(callback(observableResult));
          if (timeoutMillis != null) {
            callPromise = callWithTimeout2(callPromise, timeoutMillis);
          }
          await callPromise;
          instruments.forEach((instrument) => {
            const buffer = observableResult._buffer.get(instrument);
            if (buffer == null) {
              return;
            }
            instrument._metricStorages.forEach((metricStorage) => {
              metricStorage.record(buffer, observationTime);
            });
          });
        });
      }
      _findCallback(callback, instrument) {
        return this._callbacks.findIndex((record) => {
          return record.callback === callback && record.instrument === instrument;
        });
      }
      _findBatchCallback(callback, instruments) {
        return this._batchCallbacks.findIndex((record) => {
          return record.callback === callback && setEquals(record.instruments, instruments);
        });
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/SyncMetricStorage.js
var SyncMetricStorage;
var init_SyncMetricStorage = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/SyncMetricStorage.js"() {
    init_esm();
    init_MetricStorage();
    init_DeltaMetricProcessor();
    init_TemporalMetricProcessor();
    SyncMetricStorage = class extends MetricStorage {
      _aggregationCardinalityLimit;
      _deltaMetricStorage;
      _temporalMetricStorage;
      _attributesProcessor;
      constructor(instrumentDescriptor, aggregator, attributesProcessor, collectorHandles, aggregationCardinalityLimit) {
        super(instrumentDescriptor);
        this._aggregationCardinalityLimit = aggregationCardinalityLimit;
        this._deltaMetricStorage = new DeltaMetricProcessor(aggregator, this._aggregationCardinalityLimit);
        this._temporalMetricStorage = new TemporalMetricProcessor(aggregator, collectorHandles);
        this._attributesProcessor = attributesProcessor;
        this.hasAttributeProcessor = attributesProcessor !== void 0;
      }
      hasAttributeProcessor;
      record(value, attributes, context2, recordTime) {
        if (this._attributesProcessor !== void 0) {
          attributes = this._attributesProcessor.process(attributes, context2 ?? context.active());
        }
        this._deltaMetricStorage.record(value, attributes, recordTime);
      }
      /**
       * Collects the metrics from this storage.
       *
       * Note: This is a stateful operation and may reset any interval-related
       * state for the MetricCollector.
       */
      collect(collector, collectionTime) {
        const accumulations = this._deltaMetricStorage.collect();
        return this._temporalMetricStorage.buildMetrics(collector, this._instrumentDescriptor, accumulations, collectionTime);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/MeterSharedState.js
var MeterSharedState;
var init_MeterSharedState = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/MeterSharedState.js"() {
    init_InstrumentDescriptor();
    init_Meter();
    init_AsyncMetricStorage();
    init_MetricStorageRegistry();
    init_MultiWritableMetricStorage();
    init_ObservableRegistry();
    init_SyncMetricStorage();
    MeterSharedState = class {
      metricStorageRegistry = new MetricStorageRegistry();
      observableRegistry = new ObservableRegistry();
      meter;
      _meterProviderSharedState;
      _instrumentationScope;
      constructor(meterProviderSharedState, instrumentationScope) {
        this.meter = new Meter(this);
        this._meterProviderSharedState = meterProviderSharedState;
        this._instrumentationScope = instrumentationScope;
      }
      registerMetricStorage(descriptor) {
        const storages = this._registerMetricStorage(descriptor, SyncMetricStorage);
        if (storages.length === 1) {
          return storages[0];
        }
        return new MultiMetricStorage(storages);
      }
      registerAsyncMetricStorage(descriptor) {
        const storages = this._registerMetricStorage(descriptor, AsyncMetricStorage);
        return storages;
      }
      /**
       * @param collector opaque handle of {@link MetricCollector} which initiated the collection.
       * @param collectionTime the HrTime at which the collection was initiated.
       * @param options options for collection.
       * @returns the list of metric data collected.
       */
      async collect(collector, collectionTime, options) {
        const errors = await this.observableRegistry.observe(collectionTime, options?.timeoutMillis);
        const storages = this.metricStorageRegistry.getStorages(collector);
        if (storages.length === 0) {
          return null;
        }
        const metricDataList = [];
        storages.forEach((metricStorage) => {
          const metricData = metricStorage.collect(collector, collectionTime);
          if (metricData != null) {
            metricDataList.push(metricData);
          }
        });
        if (metricDataList.length === 0) {
          return { errors };
        }
        return {
          scopeMetrics: {
            scope: this._instrumentationScope,
            metrics: metricDataList
          },
          errors
        };
      }
      _registerMetricStorage(descriptor, MetricStorageType) {
        const views = this._meterProviderSharedState.viewRegistry.findViews(descriptor, this._instrumentationScope);
        let storages = views.map((view) => {
          const viewDescriptor = createInstrumentDescriptorWithView(view, descriptor);
          const compatibleStorage = this.metricStorageRegistry.findOrUpdateCompatibleStorage(viewDescriptor);
          if (compatibleStorage != null) {
            return compatibleStorage;
          }
          const aggregator = view.aggregation.createAggregator(viewDescriptor);
          const viewStorage = new MetricStorageType(viewDescriptor, aggregator, view.attributesProcessor, this._meterProviderSharedState.metricCollectors, view.aggregationCardinalityLimit);
          this.metricStorageRegistry.register(viewStorage);
          return viewStorage;
        });
        if (storages.length === 0) {
          const perCollectorAggregations = this._meterProviderSharedState.selectAggregations(descriptor.type);
          const collectorStorages = perCollectorAggregations.map(([collector, aggregation]) => {
            const compatibleStorage = this.metricStorageRegistry.findOrUpdateCompatibleCollectorStorage(collector, descriptor);
            if (compatibleStorage != null) {
              return compatibleStorage;
            }
            const aggregator = aggregation.createAggregator(descriptor);
            const cardinalityLimit = collector.selectCardinalityLimit(descriptor.type);
            const storage = new MetricStorageType(descriptor, aggregator, void 0, [collector], cardinalityLimit);
            this.metricStorageRegistry.registerForCollector(collector, storage);
            return storage;
          });
          storages = storages.concat(collectorStorages);
        }
        return storages;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/MeterProviderSharedState.js
var MeterProviderSharedState;
var init_MeterProviderSharedState = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/MeterProviderSharedState.js"() {
    init_utils4();
    init_ViewRegistry();
    init_MeterSharedState();
    init_AggregationOption();
    MeterProviderSharedState = class {
      viewRegistry = new ViewRegistry();
      metricCollectors = [];
      meterSharedStates = /* @__PURE__ */ new Map();
      resource;
      constructor(resource) {
        this.resource = resource;
      }
      getMeterSharedState(instrumentationScope) {
        const id = instrumentationScopeId(instrumentationScope);
        let meterSharedState = this.meterSharedStates.get(id);
        if (meterSharedState == null) {
          meterSharedState = new MeterSharedState(this, instrumentationScope);
          this.meterSharedStates.set(id, meterSharedState);
        }
        return meterSharedState;
      }
      selectAggregations(instrumentType) {
        const result = [];
        for (const collector of this.metricCollectors) {
          result.push([
            collector,
            toAggregation(collector.selectAggregation(instrumentType))
          ]);
        }
        return result;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/state/MetricCollector.js
var MetricCollector;
var init_MetricCollector = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/state/MetricCollector.js"() {
    init_esm3();
    MetricCollector = class {
      _sharedState;
      _metricReader;
      constructor(sharedState, metricReader) {
        this._sharedState = sharedState;
        this._metricReader = metricReader;
      }
      async collect(options) {
        const collectionTime = millisToHrTime(Date.now());
        const scopeMetrics = [];
        const errors = [];
        const meterCollectionPromises = Array.from(this._sharedState.meterSharedStates.values()).map(async (meterSharedState) => {
          const current = await meterSharedState.collect(this, collectionTime, options);
          if (current?.scopeMetrics != null) {
            scopeMetrics.push(current.scopeMetrics);
          }
          if (current?.errors != null) {
            errors.push(...current.errors);
          }
        });
        await Promise.all(meterCollectionPromises);
        return {
          resourceMetrics: {
            resource: this._sharedState.resource,
            scopeMetrics
          },
          errors
        };
      }
      /**
       * Delegates for MetricReader.forceFlush.
       */
      async forceFlush(options) {
        await this._metricReader.forceFlush(options);
      }
      /**
       * Delegates for MetricReader.shutdown.
       */
      async shutdown(options) {
        await this._metricReader.shutdown(options);
      }
      selectAggregationTemporality(instrumentType) {
        return this._metricReader.selectAggregationTemporality(instrumentType);
      }
      selectAggregation(instrumentType) {
        return this._metricReader.selectAggregation(instrumentType);
      }
      /**
       * Select the cardinality limit for the given {@link InstrumentType} for this
       * collector.
       */
      selectCardinalityLimit(instrumentType) {
        return this._metricReader.selectCardinalityLimit?.(instrumentType) ?? 2e3;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/view/Predicate.js
var ESCAPE, PatternPredicate, ExactPredicate;
var init_Predicate = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/view/Predicate.js"() {
    ESCAPE = /[\^$\\.+?()[\]{}|]/g;
    PatternPredicate = class _PatternPredicate {
      _matchAll;
      _regexp;
      constructor(pattern) {
        if (pattern === "*") {
          this._matchAll = true;
          this._regexp = /.*/;
        } else {
          this._matchAll = false;
          this._regexp = new RegExp(_PatternPredicate.escapePattern(pattern));
        }
      }
      match(str2) {
        if (this._matchAll) {
          return true;
        }
        return this._regexp.test(str2);
      }
      static escapePattern(pattern) {
        return `^${pattern.replace(ESCAPE, "\\$&").replace("*", ".*")}$`;
      }
      static hasWildcard(pattern) {
        return pattern.includes("*");
      }
    };
    ExactPredicate = class {
      _matchAll;
      _pattern;
      constructor(pattern) {
        this._matchAll = pattern === void 0;
        this._pattern = pattern;
      }
      match(str2) {
        if (this._matchAll) {
          return true;
        }
        if (str2 === this._pattern) {
          return true;
        }
        return false;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/view/AttributesProcessor.js
function createNoopAttributesProcessor() {
  return NOOP;
}
function createMultiAttributesProcessor(processors) {
  return new MultiAttributesProcessor(processors);
}
var NoopAttributesProcessor, MultiAttributesProcessor, NOOP;
var init_AttributesProcessor = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/view/AttributesProcessor.js"() {
    NoopAttributesProcessor = class {
      process(incoming, _context) {
        return incoming;
      }
    };
    MultiAttributesProcessor = class {
      _processors;
      constructor(processors) {
        this._processors = processors;
      }
      process(incoming, context2) {
        let filteredAttributes = incoming;
        for (const processor of this._processors) {
          filteredAttributes = processor.process(filteredAttributes, context2);
        }
        return filteredAttributes;
      }
    };
    NOOP = new NoopAttributesProcessor();
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/view/InstrumentSelector.js
var InstrumentSelector;
var init_InstrumentSelector = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/view/InstrumentSelector.js"() {
    init_Predicate();
    InstrumentSelector = class {
      _nameFilter;
      _type;
      _unitFilter;
      constructor(criteria) {
        this._nameFilter = new PatternPredicate(criteria?.name ?? "*");
        this._type = criteria?.type;
        this._unitFilter = new ExactPredicate(criteria?.unit);
      }
      getType() {
        return this._type;
      }
      getNameFilter() {
        return this._nameFilter;
      }
      getUnitFilter() {
        return this._unitFilter;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/view/MeterSelector.js
var MeterSelector;
var init_MeterSelector = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/view/MeterSelector.js"() {
    init_Predicate();
    MeterSelector = class {
      _nameFilter;
      _versionFilter;
      _schemaUrlFilter;
      constructor(criteria) {
        this._nameFilter = new ExactPredicate(criteria?.name);
        this._versionFilter = new ExactPredicate(criteria?.version);
        this._schemaUrlFilter = new ExactPredicate(criteria?.schemaUrl);
      }
      getNameFilter() {
        return this._nameFilter;
      }
      /**
       * TODO: semver filter? no spec yet.
       */
      getVersionFilter() {
        return this._versionFilter;
      }
      getSchemaUrlFilter() {
        return this._schemaUrlFilter;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/view/View.js
function isSelectorNotProvided(options) {
  return options.instrumentName == null && options.instrumentType == null && options.instrumentUnit == null && options.meterName == null && options.meterVersion == null && options.meterSchemaUrl == null;
}
function validateViewOptions(viewOptions) {
  if (isSelectorNotProvided(viewOptions)) {
    throw new Error("Cannot create view with no selector arguments supplied");
  }
  if (viewOptions.name != null && (viewOptions?.instrumentName == null || PatternPredicate.hasWildcard(viewOptions.instrumentName))) {
    throw new Error("Views with a specified name must be declared with an instrument selector that selects at most one instrument per meter.");
  }
}
var View;
var init_View = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/view/View.js"() {
    init_Predicate();
    init_AttributesProcessor();
    init_InstrumentSelector();
    init_MeterSelector();
    init_AggregationOption();
    View = class {
      name;
      description;
      aggregation;
      attributesProcessor;
      instrumentSelector;
      meterSelector;
      aggregationCardinalityLimit;
      /**
       * Create a new {@link View} instance.
       *
       * Parameters can be categorized as two types:
       *  Instrument selection criteria: Used to describe the instrument(s) this view will be applied to.
       *  Will be treated as additive (the Instrument has to meet all the provided criteria to be selected).
       *
       *  Metric stream altering: Alter the metric stream of instruments selected by instrument selection criteria.
       *
       * @param viewOptions {@link ViewOptions} for altering the metric stream and instrument selection.
       * @param viewOptions.name
       * Alters the metric stream:
       *  This will be used as the name of the metrics stream.
       *  If not provided, the original Instrument name will be used.
       * @param viewOptions.description
       * Alters the metric stream:
       *  This will be used as the description of the metrics stream.
       *  If not provided, the original Instrument description will be used by default.
       * @param viewOptions.attributesProcessors
       * Alters the metric stream:
       *  If provided, the attributes will be modified as defined by the added processors.
       *  If not provided, all attribute keys will be used by default.
       * @param viewOptions.aggregationCardinalityLimit
       * Alters the metric stream:
       *  Sets a limit on the number of unique attribute combinations (cardinality) that can be aggregated.
       *  If not provided, the default limit of 2000 will be used.
       * @param viewOptions.aggregation
       * Alters the metric stream:
       *  Alters the {@link Aggregation} of the metric stream.
       * @param viewOptions.instrumentName
       * Instrument selection criteria:
       *  Original name of the Instrument(s) with wildcard support.
       * @param viewOptions.instrumentType
       * Instrument selection criteria:
       *  The original type of the Instrument(s).
       * @param viewOptions.instrumentUnit
       * Instrument selection criteria:
       *  The unit of the Instrument(s).
       * @param viewOptions.meterName
       * Instrument selection criteria:
       *  The name of the Meter. No wildcard support, name must match the meter exactly.
       * @param viewOptions.meterVersion
       * Instrument selection criteria:
       *  The version of the Meter. No wildcard support, version must match exactly.
       * @param viewOptions.meterSchemaUrl
       * Instrument selection criteria:
       *  The schema URL of the Meter. No wildcard support, schema URL must match exactly.
       *
       * @example
       * // Create a view that changes the Instrument 'my.instrument' to use to an
       * // ExplicitBucketHistogramAggregation with the boundaries [20, 30, 40]
       * new View({
       *   aggregation: new ExplicitBucketHistogramAggregation([20, 30, 40]),
       *   instrumentName: 'my.instrument'
       * })
       */
      constructor(viewOptions) {
        validateViewOptions(viewOptions);
        if (viewOptions.attributesProcessors != null) {
          this.attributesProcessor = createMultiAttributesProcessor(viewOptions.attributesProcessors);
        } else {
          this.attributesProcessor = createNoopAttributesProcessor();
        }
        this.name = viewOptions.name;
        this.description = viewOptions.description;
        this.aggregation = toAggregation(viewOptions.aggregation ?? { type: AggregationType.DEFAULT });
        this.instrumentSelector = new InstrumentSelector({
          name: viewOptions.instrumentName,
          type: viewOptions.instrumentType,
          unit: viewOptions.instrumentUnit
        });
        this.meterSelector = new MeterSelector({
          name: viewOptions.meterName,
          version: viewOptions.meterVersion,
          schemaUrl: viewOptions.meterSchemaUrl
        });
        this.aggregationCardinalityLimit = viewOptions.aggregationCardinalityLimit;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/MeterProvider.js
var MeterProvider;
var init_MeterProvider = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/MeterProvider.js"() {
    init_esm();
    init_esm4();
    init_MetricReader();
    init_MeterProviderSharedState();
    init_MetricCollector();
    init_View();
    MeterProvider = class {
      _sharedState;
      _shutdown = false;
      constructor(options) {
        this._sharedState = new MeterProviderSharedState(options?.resource ?? defaultResource());
        if (options?.views != null && options.views.length > 0) {
          for (const viewOption of options.views) {
            this._sharedState.viewRegistry.addView(new View(viewOption));
          }
        }
        if (options?.readers != null && options.readers.length > 0) {
          for (const metricReader of options.readers) {
            const collector = new MetricCollector(this._sharedState, metricReader);
            metricReader.setMetricProducer(collector);
            this._sharedState.metricCollectors.push(collector);
            if (options.sdkMetricsEnabled && metricReader instanceof MetricReader) {
              metricReader._setSelfObsMeterProvider(this);
            }
          }
        }
      }
      /**
       * Get a meter with the configuration of the MeterProvider.
       */
      getMeter(name, version = "", options = {}) {
        if (this._shutdown) {
          diag2.warn("A shutdown MeterProvider cannot provide a Meter");
          return createNoopMeter();
        }
        return this._sharedState.getMeterSharedState({
          name,
          version,
          schemaUrl: options.schemaUrl
        }).meter;
      }
      /**
       * Shut down the MeterProvider and all registered
       * MetricReaders.
       *
       * Returns a promise which is resolved when all flushes are complete.
       */
      async shutdown(options) {
        if (this._shutdown) {
          diag2.warn("shutdown may only be called once per MeterProvider");
          return;
        }
        this._shutdown = true;
        await Promise.all(this._sharedState.metricCollectors.map((collector) => {
          return collector.shutdown(options);
        }));
      }
      /**
       * Notifies all registered MetricReaders to flush any buffered data.
       *
       * Returns a promise which is resolved when all flushes are complete.
       */
      async forceFlush(options) {
        if (this._shutdown) {
          diag2.warn("invalid attempt to force flush after MeterProvider shutdown");
          return;
        }
        await Promise.all(this._sharedState.metricCollectors.map((collector) => {
          return collector.forceFlush(options);
        }));
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-metrics/build/esm/index.js
var init_esm6 = __esm({
  "node_modules/@opentelemetry/sdk-metrics/build/esm/index.js"() {
    init_AggregationTemporality();
    init_MetricData();
    init_PeriodicExportingMetricReader();
    init_MeterProvider();
    init_AggregationOption();
  }
});

// node_modules/@opentelemetry/api-logs/build/esm/types/LogRecord.js
var SeverityNumber;
var init_LogRecord = __esm({
  "node_modules/@opentelemetry/api-logs/build/esm/types/LogRecord.js"() {
    (function(SeverityNumber2) {
      SeverityNumber2[SeverityNumber2["UNSPECIFIED"] = 0] = "UNSPECIFIED";
      SeverityNumber2[SeverityNumber2["TRACE"] = 1] = "TRACE";
      SeverityNumber2[SeverityNumber2["TRACE2"] = 2] = "TRACE2";
      SeverityNumber2[SeverityNumber2["TRACE3"] = 3] = "TRACE3";
      SeverityNumber2[SeverityNumber2["TRACE4"] = 4] = "TRACE4";
      SeverityNumber2[SeverityNumber2["DEBUG"] = 5] = "DEBUG";
      SeverityNumber2[SeverityNumber2["DEBUG2"] = 6] = "DEBUG2";
      SeverityNumber2[SeverityNumber2["DEBUG3"] = 7] = "DEBUG3";
      SeverityNumber2[SeverityNumber2["DEBUG4"] = 8] = "DEBUG4";
      SeverityNumber2[SeverityNumber2["INFO"] = 9] = "INFO";
      SeverityNumber2[SeverityNumber2["INFO2"] = 10] = "INFO2";
      SeverityNumber2[SeverityNumber2["INFO3"] = 11] = "INFO3";
      SeverityNumber2[SeverityNumber2["INFO4"] = 12] = "INFO4";
      SeverityNumber2[SeverityNumber2["WARN"] = 13] = "WARN";
      SeverityNumber2[SeverityNumber2["WARN2"] = 14] = "WARN2";
      SeverityNumber2[SeverityNumber2["WARN3"] = 15] = "WARN3";
      SeverityNumber2[SeverityNumber2["WARN4"] = 16] = "WARN4";
      SeverityNumber2[SeverityNumber2["ERROR"] = 17] = "ERROR";
      SeverityNumber2[SeverityNumber2["ERROR2"] = 18] = "ERROR2";
      SeverityNumber2[SeverityNumber2["ERROR3"] = 19] = "ERROR3";
      SeverityNumber2[SeverityNumber2["ERROR4"] = 20] = "ERROR4";
      SeverityNumber2[SeverityNumber2["FATAL"] = 21] = "FATAL";
      SeverityNumber2[SeverityNumber2["FATAL2"] = 22] = "FATAL2";
      SeverityNumber2[SeverityNumber2["FATAL3"] = 23] = "FATAL3";
      SeverityNumber2[SeverityNumber2["FATAL4"] = 24] = "FATAL4";
    })(SeverityNumber || (SeverityNumber = {}));
  }
});

// node_modules/@opentelemetry/api-logs/build/esm/NoopLogger.js
function createNoopLogger() {
  return NOOP_LOGGER;
}
var NoopLogger, NOOP_LOGGER;
var init_NoopLogger = __esm({
  "node_modules/@opentelemetry/api-logs/build/esm/NoopLogger.js"() {
    NoopLogger = class {
      emit(_logRecord) {
      }
      enabled() {
        return false;
      }
    };
    NOOP_LOGGER = new NoopLogger();
  }
});

// node_modules/@opentelemetry/api-logs/build/esm/internal/global-utils.js
function makeGetter(requiredVersion, instance, fallback) {
  return (version) => version === requiredVersion ? instance : fallback;
}
var GLOBAL_LOGS_API_KEY, _global2, API_BACKWARDS_COMPATIBILITY_VERSION;
var init_global_utils2 = __esm({
  "node_modules/@opentelemetry/api-logs/build/esm/internal/global-utils.js"() {
    GLOBAL_LOGS_API_KEY = /* @__PURE__ */ Symbol.for("io.opentelemetry.js.api.logs");
    _global2 = globalThis;
    API_BACKWARDS_COMPATIBILITY_VERSION = 1;
  }
});

// node_modules/@opentelemetry/api-logs/build/esm/NoopLoggerProvider.js
var NoopLoggerProvider, NOOP_LOGGER_PROVIDER;
var init_NoopLoggerProvider = __esm({
  "node_modules/@opentelemetry/api-logs/build/esm/NoopLoggerProvider.js"() {
    init_NoopLogger();
    NoopLoggerProvider = class {
      getLogger(_name, _version, _options) {
        return new NoopLogger();
      }
    };
    NOOP_LOGGER_PROVIDER = new NoopLoggerProvider();
  }
});

// node_modules/@opentelemetry/api-logs/build/esm/ProxyLogger.js
var ProxyLogger;
var init_ProxyLogger = __esm({
  "node_modules/@opentelemetry/api-logs/build/esm/ProxyLogger.js"() {
    init_NoopLogger();
    ProxyLogger = class {
      constructor(provider, name, version, options) {
        this._provider = provider;
        this.name = name;
        this.version = version;
        this.options = options;
      }
      /**
       * Emit a log record. This method should only be used by log appenders.
       *
       * @param logRecord
       */
      emit(logRecord) {
        this._getLogger().emit(logRecord);
      }
      enabled(options) {
        return this._getLogger().enabled(options);
      }
      /**
       * Try to get a logger from the proxy logger provider.
       * If the proxy logger provider has no delegate, return a noop logger.
       */
      _getLogger() {
        if (this._delegate) {
          return this._delegate;
        }
        const logger = this._provider._getDelegateLogger(this.name, this.version, this.options);
        if (!logger) {
          return NOOP_LOGGER;
        }
        this._delegate = logger;
        return this._delegate;
      }
    };
  }
});

// node_modules/@opentelemetry/api-logs/build/esm/ProxyLoggerProvider.js
var ProxyLoggerProvider;
var init_ProxyLoggerProvider = __esm({
  "node_modules/@opentelemetry/api-logs/build/esm/ProxyLoggerProvider.js"() {
    init_NoopLoggerProvider();
    init_ProxyLogger();
    ProxyLoggerProvider = class {
      getLogger(name, version, options) {
        var _a;
        return (_a = this._getDelegateLogger(name, version, options)) !== null && _a !== void 0 ? _a : new ProxyLogger(this, name, version, options);
      }
      /**
       * Get the delegate logger provider.
       * Used by tests only.
       * @internal
       */
      _getDelegate() {
        var _a;
        return (_a = this._delegate) !== null && _a !== void 0 ? _a : NOOP_LOGGER_PROVIDER;
      }
      /**
       * Set the delegate logger provider
       * @internal
       */
      _setDelegate(delegate) {
        this._delegate = delegate;
      }
      /**
       * @internal
       */
      _getDelegateLogger(name, version, options) {
        var _a;
        return (_a = this._delegate) === null || _a === void 0 ? void 0 : _a.getLogger(name, version, options);
      }
    };
  }
});

// node_modules/@opentelemetry/api-logs/build/esm/api/logs.js
var LogsAPI;
var init_logs = __esm({
  "node_modules/@opentelemetry/api-logs/build/esm/api/logs.js"() {
    init_global_utils2();
    init_NoopLoggerProvider();
    init_ProxyLoggerProvider();
    LogsAPI = class _LogsAPI {
      constructor() {
        this._proxyLoggerProvider = new ProxyLoggerProvider();
      }
      static getInstance() {
        if (!this._instance) {
          this._instance = new _LogsAPI();
        }
        return this._instance;
      }
      setGlobalLoggerProvider(provider) {
        if (_global2[GLOBAL_LOGS_API_KEY]) {
          return this.getLoggerProvider();
        }
        _global2[GLOBAL_LOGS_API_KEY] = makeGetter(API_BACKWARDS_COMPATIBILITY_VERSION, provider, NOOP_LOGGER_PROVIDER);
        this._proxyLoggerProvider._setDelegate(provider);
        return provider;
      }
      /**
       * Returns the global logger provider.
       *
       * @returns LoggerProvider
       */
      getLoggerProvider() {
        var _a, _b;
        return (_b = (_a = _global2[GLOBAL_LOGS_API_KEY]) === null || _a === void 0 ? void 0 : _a.call(_global2, API_BACKWARDS_COMPATIBILITY_VERSION)) !== null && _b !== void 0 ? _b : this._proxyLoggerProvider;
      }
      /**
       * Returns a Logger, creating one if one with the given name, version,
       * schemaUrl, and attributes is not already created.
       *
       * Getting a Logger may be expensive, especially when `attributes` are
       * provided. Reuse Logger instances where possible instead of calling
       * `getLogger()` on hot paths.
       *
       * @param name The name of the logger or instrumentation library.
       * @param version The version of the logger or instrumentation library.
       * @param options The options of the logger or instrumentation library.
       * @returns {@link Logger}
       */
      getLogger(name, version, options) {
        return this.getLoggerProvider().getLogger(name, version, options);
      }
      /** Remove the global logger provider */
      disable() {
        delete _global2[GLOBAL_LOGS_API_KEY];
        this._proxyLoggerProvider = new ProxyLoggerProvider();
      }
    };
  }
});

// node_modules/@opentelemetry/api-logs/build/esm/index.js
var logs;
var init_esm7 = __esm({
  "node_modules/@opentelemetry/api-logs/build/esm/index.js"() {
    init_LogRecord();
    init_NoopLogger();
    init_logs();
    logs = LogsAPI.getInstance();
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/utils/validation.js
function isLogAttributeValue(val) {
  return isLogAttributeValueInternal(val, /* @__PURE__ */ new WeakSet());
}
function isLogAttributeValueInternal(val, visited) {
  if (val == null) {
    return true;
  }
  if (typeof val === "string" || typeof val === "number" || typeof val === "boolean") {
    return true;
  }
  if (val instanceof Uint8Array) {
    return true;
  }
  if (typeof val === "object") {
    if (visited.has(val)) {
      return false;
    }
    visited.add(val);
    if (Array.isArray(val)) {
      for (const item of val) {
        if (!isLogAttributeValueInternal(item, visited)) {
          return false;
        }
      }
      return true;
    }
    const obj = val;
    if (obj.constructor !== Object && obj.constructor !== void 0) {
      return false;
    }
    for (const key in obj) {
      if (Object.prototype.hasOwnProperty.call(obj, key) && !isLogAttributeValueInternal(obj[key], visited)) {
        return false;
      }
    }
    return true;
  }
  return false;
}
function addAttribute(attributes, limits, currentAttributesCount, key, value) {
  if (key.length === 0) {
    diag2.warn(`Invalid attribute key: ${key}`);
    return AddAttributeDecision.DROP_INVALID;
  }
  if (!isLogAttributeValue(value)) {
    diag2.warn(`Invalid attribute value set for key: ${key}`);
    return AddAttributeDecision.DROP_INVALID;
  }
  const isNewKey = !Object.prototype.hasOwnProperty.call(attributes, key);
  if (isNewKey && currentAttributesCount >= limits.attributeCountLimit) {
    return AddAttributeDecision.DROP_LIMIT_REACHED;
  }
  attributes[key] = truncateToSize(value, limits.attributeValueLengthLimit);
  if (isNewKey) {
    return AddAttributeDecision.ADD_NEW;
  }
  return AddAttributeDecision.ADD_OVERWRITE_EXISTING;
}
function truncateToSize(value, limit) {
  if (limit <= 0) {
    diag2.warn(`Attribute value limit must be positive, got ${limit}`);
    return value;
  }
  if (value == null) {
    return value;
  }
  if (typeof value === "string") {
    if (value.length <= limit) {
      return value;
    }
    return value.substring(0, limit);
  }
  if (value instanceof Uint8Array) {
    return value;
  }
  if (Array.isArray(value)) {
    return value.map((val) => truncateToSize(val, limit));
  }
  if (typeof value === "object") {
    const truncatedObj = {};
    for (const [k, v] of Object.entries(value)) {
      truncatedObj[k] = truncateToSize(v, limit);
    }
    return truncatedObj;
  }
  return value;
}
function normalizeScopeAttributes(limits, attributes) {
  if (attributes == null) {
    return {};
  }
  const normalizedAttributes = {};
  let currentAttributesCount = 0;
  let droppedAttributesCount = 0;
  for (const [key, value] of Object.entries(attributes)) {
    const decision = addAttribute(normalizedAttributes, limits, currentAttributesCount, key, value);
    if (decision === AddAttributeDecision.ADD_NEW) {
      currentAttributesCount += 1;
    } else if (decision === AddAttributeDecision.DROP_INVALID) {
      droppedAttributesCount += 1;
    } else if (decision === AddAttributeDecision.DROP_LIMIT_REACHED) {
      droppedAttributesCount += 1;
    } else {
    }
  }
  return {
    attributes: currentAttributesCount > 0 ? normalizedAttributes : void 0,
    droppedAttributesCount
  };
}
var AddAttributeDecision;
var init_validation = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/utils/validation.js"() {
    init_esm();
    (function(AddAttributeDecision2) {
      AddAttributeDecision2[AddAttributeDecision2["DROP_INVALID"] = 0] = "DROP_INVALID";
      AddAttributeDecision2[AddAttributeDecision2["DROP_LIMIT_REACHED"] = 1] = "DROP_LIMIT_REACHED";
      AddAttributeDecision2[AddAttributeDecision2["ADD_NEW"] = 2] = "ADD_NEW";
      AddAttributeDecision2[AddAttributeDecision2["ADD_OVERWRITE_EXISTING"] = 3] = "ADD_OVERWRITE_EXISTING";
    })(AddAttributeDecision || (AddAttributeDecision = {}));
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/LogRecordImpl.js
var LogRecordImpl;
var init_LogRecordImpl = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/LogRecordImpl.js"() {
    init_esm();
    init_esm3();
    init_esm2();
    init_validation();
    LogRecordImpl = class {
      resource;
      instrumentationScope;
      attributes = {};
      _hrTime;
      _hrTimeObserved;
      _spanContext;
      _severityText;
      _severityNumber;
      _body;
      _eventName;
      _attributesCount = 0;
      _droppedAttributesCount = 0;
      _isReadonly = false;
      _logRecordLimits;
      get hrTime() {
        return this._hrTime;
      }
      set hrTime(hrTime2) {
        if (this._isLogRecordReadonly()) {
          return;
        }
        this._hrTime = hrTime2;
      }
      get hrTimeObserved() {
        return this._hrTimeObserved;
      }
      set hrTimeObserved(hrTimeObserved) {
        if (this._isLogRecordReadonly()) {
          return;
        }
        this._hrTimeObserved = hrTimeObserved;
      }
      get spanContext() {
        return this._spanContext;
      }
      set spanContext(spanContext) {
        if (this._isLogRecordReadonly()) {
          return;
        }
        this._spanContext = spanContext;
      }
      set severityText(severityText) {
        if (this._isLogRecordReadonly()) {
          return;
        }
        this._severityText = severityText;
      }
      get severityText() {
        return this._severityText;
      }
      set severityNumber(severityNumber) {
        if (this._isLogRecordReadonly()) {
          return;
        }
        this._severityNumber = severityNumber;
      }
      get severityNumber() {
        return this._severityNumber;
      }
      set body(body) {
        if (this._isLogRecordReadonly()) {
          return;
        }
        this._body = body;
      }
      get body() {
        return this._body;
      }
      get eventName() {
        return this._eventName;
      }
      set eventName(eventName) {
        if (this._isLogRecordReadonly()) {
          return;
        }
        this._eventName = eventName;
      }
      get droppedAttributesCount() {
        return this._droppedAttributesCount;
      }
      constructor(_sharedState, instrumentationScope, logRecord) {
        const { timestamp, observedTimestamp, eventName, severityNumber, severityText, body, attributes = {}, exception, context: context2 } = logRecord;
        const now = Date.now();
        this._hrTime = timeInputToHrTime(timestamp ?? now);
        this._hrTimeObserved = timeInputToHrTime(observedTimestamp ?? now);
        if (context2) {
          const spanContext = trace.getSpanContext(context2);
          if (spanContext && isSpanContextValid(spanContext)) {
            this._spanContext = spanContext;
          }
        }
        this.severityNumber = severityNumber;
        this.severityText = severityText;
        this.body = body;
        this.resource = _sharedState.resource;
        this.instrumentationScope = instrumentationScope;
        this._logRecordLimits = _sharedState.logRecordLimits;
        this._eventName = eventName;
        this.setAttributes(attributes);
        if (exception != null) {
          this._setException(exception);
        }
      }
      setAttribute(key, value) {
        if (this._isLogRecordReadonly()) {
          return this;
        }
        const decision = addAttribute(this.attributes, this._logRecordLimits, this._attributesCount, key, value);
        if (decision === AddAttributeDecision.DROP_LIMIT_REACHED) {
          this._droppedAttributesCount++;
          if (this._droppedAttributesCount === 1) {
            diag2.warn("Dropping extra attributes.");
          }
        } else if (decision === AddAttributeDecision.ADD_NEW) {
          this._attributesCount++;
        }
        return this;
      }
      setAttributes(attributes) {
        for (const [k, v] of Object.entries(attributes)) {
          this.setAttribute(k, v);
        }
        return this;
      }
      setBody(body) {
        this.body = body;
        return this;
      }
      setEventName(eventName) {
        this.eventName = eventName;
        return this;
      }
      setSeverityNumber(severityNumber) {
        this.severityNumber = severityNumber;
        return this;
      }
      setSeverityText(severityText) {
        this.severityText = severityText;
        return this;
      }
      /**
       * @internal
       * A LogRecordProcessor may freely modify logRecord for the duration of the OnEmit call.
       * If logRecord is needed after OnEmit returns (i.e. for asynchronous processing) only reads are permitted.
       */
      _makeReadonly() {
        this._isReadonly = true;
      }
      _setException(exception) {
        let hasMinimumAttributes = false;
        if (typeof exception === "string" || typeof exception === "number") {
          if (!Object.hasOwn(this.attributes, ATTR_EXCEPTION_MESSAGE)) {
            this.setAttribute(ATTR_EXCEPTION_MESSAGE, String(exception));
          }
          hasMinimumAttributes = true;
        } else if (exception && typeof exception === "object") {
          const exceptionObj = exception;
          if (exceptionObj.code) {
            if (!Object.hasOwn(this.attributes, ATTR_EXCEPTION_TYPE)) {
              this.setAttribute(ATTR_EXCEPTION_TYPE, exceptionObj.code.toString());
            }
            hasMinimumAttributes = true;
          } else if (exceptionObj.name) {
            if (!Object.hasOwn(this.attributes, ATTR_EXCEPTION_TYPE)) {
              this.setAttribute(ATTR_EXCEPTION_TYPE, exceptionObj.name);
            }
            hasMinimumAttributes = true;
          }
          if (exceptionObj.message) {
            if (!Object.hasOwn(this.attributes, ATTR_EXCEPTION_MESSAGE)) {
              this.setAttribute(ATTR_EXCEPTION_MESSAGE, exceptionObj.message);
            }
            hasMinimumAttributes = true;
          }
          if (exceptionObj.stack) {
            if (!Object.hasOwn(this.attributes, ATTR_EXCEPTION_STACKTRACE)) {
              this.setAttribute(ATTR_EXCEPTION_STACKTRACE, exceptionObj.stack);
            }
            hasMinimumAttributes = true;
          }
        }
        if (!hasMinimumAttributes) {
          diag2.warn(`Failed to record an exception ${exception}`);
        }
      }
      _isLogRecordReadonly() {
        if (this._isReadonly) {
          diag2.warn("Can not execute the operation on emitted log record");
        }
        return this._isReadonly;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/Logger.js
var Logger;
var init_Logger = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/Logger.js"() {
    init_esm7();
    init_esm();
    init_LogRecordImpl();
    Logger = class {
      _instrumentationScope;
      _sharedState;
      _loggerConfig;
      constructor(instrumentationScope, sharedState) {
        this._instrumentationScope = instrumentationScope;
        this._sharedState = sharedState;
        this._loggerConfig = this._sharedState.getLoggerConfig(this._instrumentationScope);
      }
      emit(logRecord) {
        const currentContext = logRecord.context || context.active();
        if (!this.enabled(logRecord)) {
          return;
        }
        const logRecordInstance = new LogRecordImpl(this._sharedState, this._instrumentationScope, {
          context: currentContext,
          ...logRecord
        });
        this._sharedState.loggerMetrics.emitLog();
        this._sharedState.activeProcessor.onEmit(logRecordInstance, currentContext);
        logRecordInstance._makeReadonly();
      }
      enabled(options) {
        if (this._sharedState.hasShutdown) {
          return false;
        }
        const loggerConfig = this._loggerConfig;
        if (loggerConfig.disabled) {
          return false;
        }
        const severityNumber = options?.severityNumber;
        if (typeof severityNumber === "number" && severityNumber !== SeverityNumber.UNSPECIFIED && severityNumber < loggerConfig.minimumSeverity) {
          return false;
        }
        const currentContext = options?.context || context.active();
        if (loggerConfig.traceBased) {
          const spanContext = trace.getSpanContext(currentContext);
          if (spanContext && isSpanContextValid(spanContext)) {
            const isSampled = (spanContext.traceFlags & TraceFlags.SAMPLED) === TraceFlags.SAMPLED;
            if (!isSampled) {
              return false;
            }
          }
        }
        const enabledOpts = {
          context: currentContext,
          instrumentationScope: this._instrumentationScope,
          severityNumber: options?.severityNumber,
          eventName: options?.eventName
        };
        for (const processor of this._sharedState.processors) {
          if (!processor.enabled || processor.enabled(enabledOpts)) {
            return true;
          }
        }
        return false;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/export/NoopLogRecordProcessor.js
var NoopLogRecordProcessor;
var init_NoopLogRecordProcessor = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/export/NoopLogRecordProcessor.js"() {
    NoopLogRecordProcessor = class {
      forceFlush() {
        return Promise.resolve();
      }
      onEmit(_logRecord, _context) {
      }
      shutdown() {
        return Promise.resolve();
      }
      enabled(_options) {
        return false;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/MultiLogRecordProcessor.js
var MultiLogRecordProcessor;
var init_MultiLogRecordProcessor = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/MultiLogRecordProcessor.js"() {
    init_esm3();
    MultiLogRecordProcessor = class {
      processors;
      constructor(processors) {
        this.processors = processors;
      }
      async forceFlush(options) {
        const timeout = options?.timeoutMillis ?? 3e4;
        await Promise.all(this.processors.map((processor) => callWithTimeout(processor.forceFlush(), timeout)));
      }
      onEmit(logRecord, context2) {
        this.processors.forEach((processors) => processors.onEmit(logRecord, context2));
      }
      async shutdown() {
        await Promise.all(this.processors.map((processor) => processor.shutdown()));
      }
      enabled(options) {
        for (const processor of this.processors) {
          if (!processor.enabled || processor.enabled(options)) {
            return true;
          }
        }
        return false;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/internal/utils.js
function normalizeAnyValue(value) {
  if (value === void 0) {
    return ["u", null];
  }
  if (value === null) {
    return ["n", null];
  }
  const valueType = typeof value;
  if (valueType === "string") {
    return ["s", value];
  }
  if (valueType === "boolean") {
    return ["b", value];
  }
  if (valueType === "number") {
    if (Number.isNaN(value))
      return ["nan", null];
    if (value === Infinity)
      return ["inf", null];
    if (value === -Infinity)
      return ["-inf", null];
    if (Object.is(value, -0))
      return ["n0", null];
    return ["d", value];
  }
  if (value instanceof Uint8Array) {
    return ["bytes", Array.from(value)];
  }
  if (Array.isArray(value)) {
    return ["arr", value.map(normalizeAnyValue)];
  }
  return [
    "map",
    Object.entries(value).sort(([a], [b]) => a.localeCompare(b)).map(([k, v]) => [k, normalizeAnyValue(v)])
  ];
}
function getInstrumentationScopeKey(scope) {
  return JSON.stringify([
    scope.name,
    scope.version || "",
    scope.schemaUrl || "",
    normalizeAnyValue(scope.attributes),
    // we include the dropped attributes count to avoid collisions between scopes with the same identifying
    // characteristics, but different dropped counts. While there still can be collisions this is the best we can do if
    // we want to resolve the same logger without relying on object identity.
    scope.droppedAttributesCount ?? 0
  ]);
}
var init_utils5 = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/internal/utils.js"() {
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/semconv.js
var METRIC_OTEL_SDK_LOG_CREATED, METRIC_OTEL_SDK_PROCESSOR_LOG_PROCESSED, METRIC_OTEL_SDK_PROCESSOR_LOG_QUEUE_CAPACITY, METRIC_OTEL_SDK_PROCESSOR_LOG_QUEUE_SIZE, ATTR_OTEL_COMPONENT_NAME3, ATTR_OTEL_COMPONENT_TYPE3, OTEL_COMPONENT_TYPE_VALUE_BATCHING_LOG_PROCESSOR, OTEL_COMPONENT_TYPE_VALUE_SIMPLE_LOG_PROCESSOR, ATTR_ERROR_TYPE3;
var init_semconv4 = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/semconv.js"() {
    METRIC_OTEL_SDK_LOG_CREATED = "otel.sdk.log.created";
    METRIC_OTEL_SDK_PROCESSOR_LOG_PROCESSED = "otel.sdk.processor.log.processed";
    METRIC_OTEL_SDK_PROCESSOR_LOG_QUEUE_CAPACITY = "otel.sdk.processor.log.queue.capacity";
    METRIC_OTEL_SDK_PROCESSOR_LOG_QUEUE_SIZE = "otel.sdk.processor.log.queue.size";
    ATTR_OTEL_COMPONENT_NAME3 = "otel.component.name";
    ATTR_OTEL_COMPONENT_TYPE3 = "otel.component.type";
    OTEL_COMPONENT_TYPE_VALUE_BATCHING_LOG_PROCESSOR = "batching_log_processor";
    OTEL_COMPONENT_TYPE_VALUE_SIMPLE_LOG_PROCESSOR = "simple_log_processor";
    ATTR_ERROR_TYPE3 = "error.type";
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/LoggerMetrics.js
var LoggerMetrics;
var init_LoggerMetrics = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/LoggerMetrics.js"() {
    init_semconv4();
    LoggerMetrics = class {
      createdLogs;
      constructor(meter) {
        this.createdLogs = meter.createCounter(METRIC_OTEL_SDK_LOG_CREATED, {
          unit: "{log_record}",
          description: "The number of logs submitted to enabled SDK Loggers."
        });
      }
      emitLog() {
        this.createdLogs.add(1);
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/version.js
var VERSION5;
var init_version5 = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/version.js"() {
    VERSION5 = "0.223.0";
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/internal/LoggerProviderSharedState.js
var DEFAULT_LOGGER_CONFIG, DEFAULT_LOGGER_CONFIGURATOR, LoggerProviderSharedState;
var init_LoggerProviderSharedState = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/internal/LoggerProviderSharedState.js"() {
    init_esm();
    init_esm7();
    init_NoopLogRecordProcessor();
    init_MultiLogRecordProcessor();
    init_utils5();
    init_LoggerMetrics();
    init_version5();
    DEFAULT_LOGGER_CONFIG = {
      disabled: false,
      minimumSeverity: SeverityNumber.UNSPECIFIED,
      traceBased: false
    };
    DEFAULT_LOGGER_CONFIGURATOR = () => ({
      ...DEFAULT_LOGGER_CONFIG
    });
    LoggerProviderSharedState = class {
      loggers = /* @__PURE__ */ new Map();
      activeProcessor;
      registeredLogRecordProcessors = [];
      resource;
      logRecordLimits;
      processors;
      loggerMetrics;
      hasShutdown = false;
      _loggerConfigurator;
      _loggerConfigs = /* @__PURE__ */ new Map();
      constructor(resource, logRecordLimits, processors, loggerConfigurator, meterProvider) {
        this.resource = resource;
        this.logRecordLimits = logRecordLimits;
        this.processors = processors;
        if (processors.length > 0) {
          this.registeredLogRecordProcessors = processors;
          this.activeProcessor = new MultiLogRecordProcessor(this.registeredLogRecordProcessors);
        } else {
          this.activeProcessor = new NoopLogRecordProcessor();
        }
        this._loggerConfigurator = loggerConfigurator ?? DEFAULT_LOGGER_CONFIGURATOR;
        const meter = meterProvider ? meterProvider.getMeter("@opentelemetry/sdk-logs", VERSION5) : createNoopMeter();
        this.loggerMetrics = new LoggerMetrics(meter);
      }
      /**
       * Get the LoggerConfig for a given instrumentation scope.
       * Uses the LoggerConfigurator function to compute the config on first access
       * and caches the result.
       *
       * @experimental This feature is in development as per the OpenTelemetry specification.
       */
      getLoggerConfig(instrumentationScope) {
        const key = getInstrumentationScopeKey(instrumentationScope);
        let config = this._loggerConfigs.get(key);
        if (config) {
          return config;
        }
        config = this._loggerConfigurator(instrumentationScope);
        this._loggerConfigs.set(key, config);
        return config;
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/LoggerProvider.js
var DEFAULT_LOGGER_NAME, LoggerProvider;
var init_LoggerProvider = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/LoggerProvider.js"() {
    init_esm();
    init_esm7();
    init_esm4();
    init_esm3();
    init_Logger();
    init_LoggerProviderSharedState();
    init_utils5();
    init_validation();
    DEFAULT_LOGGER_NAME = "unknown";
    LoggerProvider = class {
      _shutdownOnce;
      _sharedState;
      constructor(config = {}) {
        const mergedConfig = {
          resource: config.resource ?? defaultResource(),
          logRecordLimits: {
            attributeCountLimit: config.logRecordLimits?.attributeCountLimit ?? 128,
            attributeValueLengthLimit: config.logRecordLimits?.attributeValueLengthLimit ?? Infinity
          },
          loggerConfigurator: config.loggerConfigurator ?? DEFAULT_LOGGER_CONFIGURATOR,
          processors: config.processors ?? [],
          meterProvider: config.meterProvider
        };
        this._sharedState = new LoggerProviderSharedState(mergedConfig.resource, mergedConfig.logRecordLimits, mergedConfig.processors, mergedConfig.loggerConfigurator, mergedConfig.meterProvider);
        this._shutdownOnce = new BindOnceFuture(this._shutdown, this);
      }
      /**
       * Get a logger with the configuration of the LoggerProvider.
       */
      getLogger(name, version, options) {
        if (this._shutdownOnce.isCalled) {
          diag2.warn("A shutdown LoggerProvider cannot provide a Logger");
          return createNoopLogger();
        }
        if (!name) {
          diag2.warn("Logger requested without instrumentation scope name.");
        }
        const loggerName = name || DEFAULT_LOGGER_NAME;
        const instrumentationScope = {
          name: loggerName,
          version,
          schemaUrl: options?.schemaUrl,
          ...normalizeScopeAttributes(this._sharedState.logRecordLimits, options?.attributes)
        };
        const key = getInstrumentationScopeKey(instrumentationScope);
        if (!this._sharedState.loggers.has(key)) {
          this._sharedState.loggers.set(key, new Logger(instrumentationScope, this._sharedState));
        }
        return this._sharedState.loggers.get(key);
      }
      /**
       * Notifies all registered LogRecordProcessor to flush any buffered data.
       *
       * Returns a promise which is resolved when all flushes are complete.
       */
      forceFlush(options) {
        if (this._shutdownOnce.isCalled) {
          diag2.warn("invalid attempt to force flush after LoggerProvider shutdown");
          return this._shutdownOnce.promise;
        }
        return this._sharedState.activeProcessor.forceFlush(options);
      }
      /**
       * Flush all buffered data and shut down the LoggerProvider and all registered
       * LogRecordProcessor.
       *
       * Returns a promise which is resolved when all flushes are complete.
       */
      shutdown() {
        if (this._shutdownOnce.isCalled) {
          diag2.warn("shutdown may only be called once per LoggerProvider");
          return this._shutdownOnce.promise;
        }
        return this._shutdownOnce.call();
      }
      _shutdown() {
        this._sharedState.hasShutdown = true;
        return this._sharedState.activeProcessor.shutdown();
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/export/LogRecordProcessorMetrics.js
var componentCounter3, LogRecordProcessorMetrics;
var init_LogRecordProcessorMetrics = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/export/LogRecordProcessorMetrics.js"() {
    init_semconv4();
    componentCounter3 = /* @__PURE__ */ new Map();
    LogRecordProcessorMetrics = class {
      processedLogs;
      queueSize;
      queueSizeCallback;
      standardAttrs;
      droppedAttrs;
      constructor(componentType, meter, queueConfig) {
        const counter = componentCounter3.get(componentType) ?? 0;
        componentCounter3.set(componentType, counter + 1);
        this.standardAttrs = {
          [ATTR_OTEL_COMPONENT_TYPE3]: componentType,
          [ATTR_OTEL_COMPONENT_NAME3]: `${componentType}/${counter}`
        };
        this.droppedAttrs = {
          ...this.standardAttrs,
          [ATTR_ERROR_TYPE3]: "queue_full"
        };
        this.processedLogs = meter.createCounter(METRIC_OTEL_SDK_PROCESSOR_LOG_PROCESSED, {
          unit: "{log_record}",
          description: "The number of log records for which the processing has finished, either successful or failed."
        });
        if (queueConfig) {
          const { capacity, getQueueSize } = queueConfig;
          const queueCapacity = meter.createUpDownCounter(METRIC_OTEL_SDK_PROCESSOR_LOG_QUEUE_CAPACITY, {
            unit: "{log_record}",
            description: "The maximum number of log records the queue of a given instance of an SDK log processor can hold."
          });
          queueCapacity.add(capacity, this.standardAttrs);
          this.queueSize = meter.createObservableUpDownCounter(METRIC_OTEL_SDK_PROCESSOR_LOG_QUEUE_SIZE, {
            unit: "{log_record}",
            description: "The number of log records in the queue of a given instance of an SDK log processor."
          });
          this.queueSizeCallback = (result) => result.observe(getQueueSize(), this.standardAttrs);
          this.queueSize.addCallback(this.queueSizeCallback);
        }
      }
      dropLogs(count) {
        this.processedLogs.add(count, this.droppedAttrs);
      }
      finishLogs(count, error) {
        if (!error) {
          this.processedLogs.add(count, this.standardAttrs);
          return;
        }
        const attrs = {
          ...this.standardAttrs,
          [ATTR_ERROR_TYPE3]: error.name
        };
        this.processedLogs.add(count, attrs);
      }
      shutdown() {
        if (this.queueSize && this.queueSizeCallback) {
          this.queueSize.removeCallback(this.queueSizeCallback);
        }
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/export/SimpleLogRecordProcessor.js
var SimpleLogRecordProcessor;
var init_SimpleLogRecordProcessor = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/export/SimpleLogRecordProcessor.js"() {
    init_esm();
    init_esm3();
    init_semconv4();
    init_LogRecordProcessorMetrics();
    SimpleLogRecordProcessor = class {
      _exporter;
      _metrics;
      _shutdownOnce;
      _unresolvedExports;
      constructor(options) {
        this._exporter = options.exporter;
        this._shutdownOnce = new BindOnceFuture(this._shutdown, this);
        this._unresolvedExports = /* @__PURE__ */ new Set();
        const meter = options?.selfObsMeterProvider ? options.selfObsMeterProvider.getMeter("@opentelemetry/sdk-logs") : createNoopMeter();
        this._metrics = new LogRecordProcessorMetrics(OTEL_COMPONENT_TYPE_VALUE_SIMPLE_LOG_PROCESSOR, meter);
      }
      onEmit(logRecord, _context) {
        if (this._shutdownOnce.isCalled) {
          return;
        }
        const doExport = () => internal._export(this._exporter, [logRecord]).then((result) => {
          this._metrics.finishLogs(1, result.error);
          if (result.code !== ExportResultCode.SUCCESS) {
            globalErrorHandler(result.error ?? new Error(`SimpleLogRecordProcessor: log record export failed (status ${result})`));
          }
        }).catch(globalErrorHandler);
        if (logRecord.resource.asyncAttributesPending) {
          const exportPromise = logRecord.resource.waitForAsyncAttributes?.().then(() => {
            this._unresolvedExports.delete(exportPromise);
            return doExport();
          }, globalErrorHandler);
          if (exportPromise != null) {
            this._unresolvedExports.add(exportPromise);
          }
        } else {
          void doExport();
        }
      }
      async forceFlush() {
        await Promise.all(Array.from(this._unresolvedExports));
      }
      shutdown() {
        return this._shutdownOnce.call();
      }
      _shutdown() {
        this._metrics.shutdown();
        return this._exporter.shutdown();
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/export/BatchLogRecordProcessorBase.js
async function waitForResources(logRecords) {
  const pendingResources = [];
  for (let i = 0, len = logRecords.length; i < len; i++) {
    const logRecord = logRecords[i];
    if (logRecord.resource.asyncAttributesPending && logRecord.resource.waitForAsyncAttributes) {
      pendingResources.push(logRecord.resource.waitForAsyncAttributes());
    }
  }
  if (pendingResources != null && pendingResources.length > 0) {
    await Promise.all(pendingResources);
  }
}
var ExportOperation, BatchLogRecordProcessorBase;
var init_BatchLogRecordProcessorBase = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/export/BatchLogRecordProcessorBase.js"() {
    init_esm();
    init_esm3();
    init_LogRecordProcessorMetrics();
    init_semconv4();
    ExportOperation = class {
      _exportCompleted;
      _exportScheduledPromise;
      _metrics;
      _exportScheduledResolve;
      constructor(exporter, logRecords, exportTimeoutMillis, metrics) {
        this._exportScheduledPromise = new Promise((resolve3) => {
          this._exportScheduledResolve = resolve3;
        });
        this._exportCompleted = this._executeExport(exporter, logRecords, exportTimeoutMillis);
        this._metrics = metrics;
      }
      /** Get the promise that resolves when the export completes */
      get exportCompleted() {
        return this._exportCompleted;
      }
      /** Get the promise that resolves when exporter.export() has been called */
      get exportScheduled() {
        return this._exportScheduledPromise;
      }
      async _executeExport(exporter, logRecords, exportTimeoutMillis) {
        try {
          await waitForResources(logRecords);
          await context.with(suppressTracing(context.active()), async () => {
            return this._exportWithTimeout(exporter, logRecords, exportTimeoutMillis);
          });
        } catch (e) {
          globalErrorHandler(e);
          this._exportScheduledResolve();
        }
      }
      async _exportWithTimeout(exporter, logRecords, exportTimeoutMillis) {
        return new Promise((resolve3, reject) => {
          const timer = setTimeout(() => {
            reject(new Error("Timeout"));
          }, exportTimeoutMillis);
          exporter.export(logRecords, (result) => {
            this._metrics.finishLogs(logRecords.length, result.error);
            clearTimeout(timer);
            if (result.code === ExportResultCode.SUCCESS) {
              resolve3();
            } else {
              reject(result.error ?? new Error("BatchLogRecordProcessor: log record export failed"));
            }
          });
          this._exportScheduledResolve();
        });
      }
    };
    BatchLogRecordProcessorBase = class {
      _maxExportBatchSize;
      _maxQueueSize;
      _scheduledDelayMillis;
      _exportTimeoutMillis;
      _exporter;
      _metrics;
      _currentExport = null;
      _finishedLogRecords = [];
      _timer;
      _shutdownOnce;
      _flushing = false;
      constructor(options) {
        this._exporter = options.exporter;
        this._maxExportBatchSize = options.maxExportBatchSize ?? 512;
        this._maxQueueSize = options.maxQueueSize ?? 2048;
        this._scheduledDelayMillis = options.scheduledDelayMillis ?? 1e3;
        this._exportTimeoutMillis = options.exportTimeoutMillis ?? 3e4;
        this._shutdownOnce = new BindOnceFuture(this._shutdown, this);
        if (this._maxExportBatchSize > this._maxQueueSize) {
          diag2.warn("BatchLogRecordProcessor: maxExportBatchSize must be smaller or equal to maxQueueSize, setting maxExportBatchSize to match maxQueueSize");
          this._maxExportBatchSize = this._maxQueueSize;
        }
        const meter = options?.selfObsMeterProvider ? options.selfObsMeterProvider.getMeter("@opentelemetry/sdk-logs") : createNoopMeter();
        this._metrics = new LogRecordProcessorMetrics(OTEL_COMPONENT_TYPE_VALUE_BATCHING_LOG_PROCESSOR, meter, {
          capacity: this._maxQueueSize,
          getQueueSize: () => this._finishedLogRecords.length
        });
      }
      onEmit(logRecord) {
        if (this._shutdownOnce.isCalled) {
          return;
        }
        this._addToBuffer(logRecord);
      }
      forceFlush() {
        if (this._shutdownOnce.isCalled) {
          return this._shutdownOnce.promise;
        }
        return this._flushAll();
      }
      /** Add a LogRecord in the buffer. */
      _addToBuffer(logRecord) {
        if (this._finishedLogRecords.length >= this._maxQueueSize) {
          this._metrics.dropLogs(1);
          return;
        }
        this._finishedLogRecords.push(logRecord);
        this._maybeStartTimer();
      }
      shutdown() {
        return this._shutdownOnce.call();
      }
      async _shutdown() {
        this.onShutdown();
        await this._flushAll();
        this._metrics.shutdown();
        await this._exporter.shutdown();
      }
      /**
       * Send all LogRecords to the exporter respecting the batch size limit
       * This function is used only on forceFlush or shutdown,
       * for all other cases _exportOneBatch should be used
       * */
      async _flushAll() {
        if (this._flushing) {
          return;
        }
        this._flushing = true;
        let toFlush = this._finishedLogRecords;
        this._finishedLogRecords = [];
        this._clearTimer();
        const inFlight = this._currentExport;
        if (inFlight !== null) {
          await this._exporter.forceFlush();
          await inFlight.exportCompleted;
          this._currentExport = null;
        }
        while (toFlush.length > 0) {
          let batch;
          if (toFlush.length <= this._maxExportBatchSize) {
            batch = toFlush;
            toFlush = [];
          } else {
            batch = toFlush.splice(0, this._maxExportBatchSize);
          }
          const exportOp = new ExportOperation(this._exporter, batch, this._exportTimeoutMillis, this._metrics);
          this._currentExport = exportOp;
          try {
            await exportOp.exportScheduled;
            await this._exporter.forceFlush();
            await exportOp.exportCompleted;
          } catch (e) {
            globalErrorHandler(e);
          } finally {
            this._currentExport = null;
          }
        }
        this._flushing = false;
        this._maybeStartTimer();
      }
      /**
       * Extracts one batch from the buffer.
       * Returns null if buffer is empty.
       */
      _extractBatch() {
        if (this._finishedLogRecords.length === 0) {
          return null;
        }
        if (this._finishedLogRecords.length <= this._maxExportBatchSize) {
          const batch = this._finishedLogRecords;
          this._finishedLogRecords = [];
          return batch;
        } else {
          return this._finishedLogRecords.splice(0, this._maxExportBatchSize);
        }
      }
      _exportOneBatch() {
        this._clearTimer();
        const logRecords = this._extractBatch();
        if (logRecords === null) {
          return;
        }
        const exportOp = new ExportOperation(this._exporter, logRecords, this._exportTimeoutMillis, this._metrics);
        this._currentExport = exportOp;
        exportOp.exportCompleted.then(() => {
          this._currentExport = null;
          this._maybeStartTimer();
        }).catch((error) => {
          this._currentExport = null;
          globalErrorHandler(error);
          this._maybeStartTimer();
        });
      }
      _maybeStartTimer() {
        if (this._shutdownOnce.isCalled) {
          return;
        }
        if (this._flushing) {
          return;
        }
        if (this._finishedLogRecords.length === 0) {
          return;
        }
        if (this._currentExport !== null) {
          return;
        }
        if (this._finishedLogRecords.length >= this._maxExportBatchSize) {
          this._exportOneBatch();
          return;
        }
        if (this._timer !== void 0) {
          return;
        }
        this._timer = setTimeout(() => {
          this._timer = void 0;
          this._exportOneBatch();
        }, this._scheduledDelayMillis);
        if (typeof this._timer !== "number") {
          this._timer.unref();
        }
      }
      _clearTimer() {
        if (this._timer !== void 0) {
          clearTimeout(this._timer);
          this._timer = void 0;
        }
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/platform/node/export/BatchLogRecordProcessor.js
var BatchLogRecordProcessor;
var init_BatchLogRecordProcessor = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/platform/node/export/BatchLogRecordProcessor.js"() {
    init_BatchLogRecordProcessorBase();
    BatchLogRecordProcessor = class extends BatchLogRecordProcessorBase {
      onShutdown() {
      }
    };
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/platform/node/index.js
var init_node3 = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/platform/node/index.js"() {
    init_BatchLogRecordProcessor();
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/platform/index.js
var init_platform3 = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/platform/index.js"() {
    init_node3();
  }
});

// node_modules/@opentelemetry/sdk-logs/build/esm/index.js
var init_esm8 = __esm({
  "node_modules/@opentelemetry/sdk-logs/build/esm/index.js"() {
    init_LoggerProvider();
    init_SimpleLogRecordProcessor();
    init_platform3();
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/OTLPExporterBase.js
var OTLPExporterBase;
var init_OTLPExporterBase = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/OTLPExporterBase.js"() {
    OTLPExporterBase = class {
      _delegate;
      constructor(delegate) {
        this._delegate = delegate;
      }
      /**
       * Export items.
       * @param items
       * @param resultCallback
       */
      export(items, resultCallback) {
        this._delegate.export(items, resultCallback);
      }
      forceFlush() {
        return this._delegate.forceFlush();
      }
      shutdown() {
        return this._delegate.shutdown();
      }
      setMetrics(metrics) {
        this._delegate.setMetrics(metrics);
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/types.js
var OTLPExporterError;
var init_types4 = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/types.js"() {
    OTLPExporterError = class extends Error {
      code;
      name = "OTLPExporterError";
      data;
      constructor(message, code, data) {
        super(message);
        this.data = data;
        this.code = code;
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/shared-configuration.js
function validateTimeoutMillis(timeoutMillis) {
  if (Number.isFinite(timeoutMillis) && timeoutMillis > 0) {
    return timeoutMillis;
  }
  throw new Error(`Configuration: timeoutMillis is invalid, expected number greater than 0 (actual: '${timeoutMillis}')`);
}
function wrapStaticHeadersInFunction(headers) {
  if (headers == null) {
    return void 0;
  }
  return async () => headers;
}
function mergeOtlpSharedConfigurationWithDefaults(userProvidedConfiguration, fallbackConfiguration, defaultConfiguration) {
  return {
    timeoutMillis: validateTimeoutMillis(userProvidedConfiguration.timeoutMillis ?? fallbackConfiguration.timeoutMillis ?? defaultConfiguration.timeoutMillis),
    concurrencyLimit: userProvidedConfiguration.concurrencyLimit ?? fallbackConfiguration.concurrencyLimit ?? defaultConfiguration.concurrencyLimit,
    compression: userProvidedConfiguration.compression ?? fallbackConfiguration.compression ?? defaultConfiguration.compression
  };
}
function getSharedConfigurationDefaults() {
  return {
    timeoutMillis: 1e4,
    concurrencyLimit: 30,
    compression: "none"
  };
}
var init_shared_configuration = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/shared-configuration.js"() {
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/bounded-queue-export-promise-handler.js
function createBoundedQueueExportPromiseHandler(options) {
  return new BoundedQueueExportPromiseHandler(options.concurrencyLimit);
}
var BoundedQueueExportPromiseHandler;
var init_bounded_queue_export_promise_handler = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/bounded-queue-export-promise-handler.js"() {
    BoundedQueueExportPromiseHandler = class {
      _concurrencyLimit;
      _sendingPromises = [];
      /**
       * @param concurrencyLimit maximum promises allowed in a queue at the same time.
       */
      constructor(concurrencyLimit) {
        this._concurrencyLimit = concurrencyLimit;
      }
      pushPromise(promise) {
        if (this.hasReachedLimit()) {
          throw new Error("Concurrency Limit reached");
        }
        this._sendingPromises.push(promise);
        const popPromise = () => {
          const index = this._sendingPromises.indexOf(promise);
          void this._sendingPromises.splice(index, 1);
        };
        promise.then(popPromise, popPromise);
      }
      hasReachedLimit() {
        return this._sendingPromises.length >= this._concurrencyLimit;
      }
      async awaitAll() {
        await Promise.all(this._sendingPromises);
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/logging-response-handler.js
function isPartialSuccessResponse(response) {
  return Object.prototype.hasOwnProperty.call(response, "partialSuccess");
}
function createLoggingPartialSuccessResponseHandler() {
  return {
    handleResponse(response) {
      if (response == null || !isPartialSuccessResponse(response) || response.partialSuccess == null || Object.keys(response.partialSuccess).length === 0) {
        return;
      }
      diag2.warn("Received Partial Success response:", JSON.stringify(response.partialSuccess));
    }
  };
}
var init_logging_response_handler = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/logging-response-handler.js"() {
    init_esm();
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/otlp-export-delegate.js
function createOtlpExportDelegate(components, settings) {
  return new OTLPExportDelegate(components.transport, components.serializer, createLoggingPartialSuccessResponseHandler(), components.promiseHandler, components.metrics, settings.timeout);
}
var OTLPExportDelegate;
var init_otlp_export_delegate = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/otlp-export-delegate.js"() {
    init_esm3();
    init_types4();
    init_logging_response_handler();
    init_esm();
    OTLPExportDelegate = class {
      _metrics;
      _diagLogger;
      _transport;
      _serializer;
      _responseHandler;
      _promiseQueue;
      _timeout;
      constructor(transport, serializer, responseHandler, promiseQueue, metrics, timeout) {
        this._transport = transport;
        this._serializer = serializer;
        this._responseHandler = responseHandler;
        this._promiseQueue = promiseQueue;
        this._timeout = timeout;
        this._diagLogger = diag2.createComponentLogger({
          namespace: "OTLPExportDelegate"
        });
        this._metrics = metrics;
      }
      export(internalRepresentation, resultCallback) {
        this._diagLogger.debug("items to be sent", internalRepresentation);
        if (this._promiseQueue.hasReachedLimit()) {
          resultCallback({
            code: ExportResultCode.FAILED,
            error: new Error("Concurrent export limit reached")
          });
          return;
        }
        const serializedRequest = this._serializer.serializeRequest(internalRepresentation);
        if (serializedRequest == null) {
          resultCallback({
            code: ExportResultCode.FAILED,
            error: new Error("Nothing to send")
          });
          return;
        }
        const finishExport = this._metrics.startExport(internalRepresentation);
        this._promiseQueue.pushPromise(this._transport.send(serializedRequest, this._timeout).then((response) => {
          if (response.status === "success") {
            finishExport(void 0);
            if (response.data != null) {
              try {
                this._responseHandler.handleResponse(this._serializer.deserializeResponse(response.data));
              } catch (e) {
                this._diagLogger.warn("Export succeeded but could not deserialize response - is the response specification compliant?", e, response.data);
              }
            }
            resultCallback({
              code: ExportResultCode.SUCCESS
            });
            return;
          } else if (response.status === "failure" && response.error) {
            finishExport(response.error);
            resultCallback({
              code: ExportResultCode.FAILED,
              error: response.error
            });
            return;
          } else if (response.status === "retryable") {
            finishExport("export_max_retries");
            resultCallback({
              code: ExportResultCode.FAILED,
              error: response.error ?? new OTLPExporterError("Export failed with retryable status")
            });
          } else {
            finishExport("export_failed");
            resultCallback({
              code: ExportResultCode.FAILED,
              error: new OTLPExporterError("Export failed with unknown error")
            });
          }
        }, (reason) => {
          finishExport(reason);
          resultCallback({
            code: ExportResultCode.FAILED,
            error: reason
          });
        }));
      }
      forceFlush() {
        return this._promiseQueue.awaitAll();
      }
      setMetrics(metrics) {
        this._metrics = metrics;
      }
      async shutdown() {
        this._diagLogger.debug("shutdown started");
        await this.forceFlush();
        this._transport.shutdown();
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/semconv.js
var ATTR_HTTP_RESPONSE_STATUS_CODE, ATTR_OTEL_COMPONENT_NAME4, ATTR_OTEL_COMPONENT_TYPE4, ATTR_SERVER_ADDRESS, ATTR_SERVER_PORT, ATTR_ERROR_TYPE4;
var init_semconv5 = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/semconv.js"() {
    ATTR_HTTP_RESPONSE_STATUS_CODE = "http.response.status_code";
    ATTR_OTEL_COMPONENT_NAME4 = "otel.component.name";
    ATTR_OTEL_COMPONENT_TYPE4 = "otel.component.type";
    ATTR_SERVER_ADDRESS = "server.address";
    ATTR_SERVER_PORT = "server.port";
    ATTR_ERROR_TYPE4 = "error.type";
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/version.js
var VERSION6;
var init_version6 = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/version.js"() {
    VERSION6 = "0.223.0";
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/ExporterMetrics.js
var componentCounter4, ExporterMetrics;
var init_ExporterMetrics = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/ExporterMetrics.js"() {
    init_esm();
    init_esm3();
    init_semconv5();
    init_version6();
    componentCounter4 = /* @__PURE__ */ new Map();
    ExporterMetrics = class {
      inflight;
      exported;
      duration;
      standardAttrs;
      responseAttributesFromError;
      helper;
      constructor(options) {
        const { componentType, metricsHelper, meterProvider, url, responseAttributesFromError } = options;
        this.responseAttributesFromError = responseAttributesFromError;
        const meter = meterProvider ? meterProvider.getMeter("@opentelemetry/otlp-exporter", VERSION6) : createNoopMeter();
        const counter = componentCounter4.get(componentType) ?? 0;
        componentCounter4.set(componentType, counter + 1);
        this.standardAttrs = {
          [ATTR_OTEL_COMPONENT_TYPE4]: componentType,
          [ATTR_OTEL_COMPONENT_NAME4]: `${componentType}/${counter}`
        };
        if (url) {
          let urlToParse = url;
          if (!url.includes("://")) {
            urlToParse = `http://${url}`;
          }
          try {
            const parsedUrl = new URL(urlToParse);
            this.standardAttrs[ATTR_SERVER_ADDRESS] = parsedUrl.hostname;
            let port = void 0;
            if (parsedUrl.port) {
              port = Number(parsedUrl.port);
            } else if (parsedUrl.protocol === "http:") {
              port = 80;
            } else if (parsedUrl.protocol === "https:") {
              port = 443;
            }
            if (typeof port === "number") {
              this.standardAttrs[ATTR_SERVER_PORT] = port;
            }
          } catch {
          }
        }
        this.helper = metricsHelper;
        this.inflight = meter.createUpDownCounter(`otel.sdk.exporter.${this.helper.name}.inflight`, {
          unit: `{${this.helper.name}}`,
          description: `The number of ${this.helper.name}s which were passed to the exporter, but that have not been exported yet (neither successful, nor failed).`
        });
        this.exported = meter.createCounter(`otel.sdk.exporter.${this.helper.name}.exported`, {
          unit: `{${this.helper.name}}`,
          description: `The number of ${this.helper.name}s for which the export has finished, either successful or failed.`
        });
        this.duration = meter.createHistogram("otel.sdk.exporter.operation.duration", {
          unit: "s",
          description: "The duration of exporting a batch of telemetry records.",
          advice: {
            explicitBucketBoundaries: []
          }
        });
      }
      startExport(request) {
        const numItems = this.helper.countItems(request);
        const startTime = hrTime();
        this.inflight.add(numItems, this.standardAttrs);
        return (error) => {
          const endTime = hrTime();
          this.inflight.add(-numItems, this.standardAttrs);
          const exportedAttrs = error ? {
            ...this.standardAttrs,
            [ATTR_ERROR_TYPE4]: error instanceof Error ? error.name : "export_failed"
          } : this.standardAttrs;
          this.exported.add(numItems, exportedAttrs);
          const durationAttrs = {
            ...exportedAttrs,
            ...this.responseAttributesFromError(error)
          };
          const duration = hrTimeToMilliseconds(hrTimeDuration(startTime, endTime)) / 1e3;
          this.duration.record(duration, durationAttrs);
        };
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/index.js
var init_esm9 = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/index.js"() {
    init_OTLPExporterBase();
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/metrics/index.js
var MetricsExporterMetricsHelper;
var init_metrics = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/metrics/index.js"() {
    MetricsExporterMetricsHelper = {
      name: "metric_data_point",
      countItems: (request) => {
        let count = 0;
        for (const scopeMetrics of request.scopeMetrics) {
          for (const metric of scopeMetrics.metrics) {
            count += metric.dataPoints.length;
          }
        }
        return count;
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/trace/index.js
var TraceExporterMetricsHelper;
var init_trace3 = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/trace/index.js"() {
    TraceExporterMetricsHelper = {
      name: "span",
      countItems: (request) => request.length
    };
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/logs/index.js
var LogsExporterMetricsHelper;
var init_logs2 = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/logs/index.js"() {
    LogsExporterMetricsHelper = {
      name: "log",
      countItems: (request) => request.length
    };
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/common/protobuf/utils.js
function estimateVarintSize(v) {
  if (v < 0)
    return 10;
  if (v < 128)
    return 1;
  if (v < 16384)
    return 2;
  if (v < 2097152)
    return 3;
  if (v < 268435456)
    return 4;
  if (v < 34359738368)
    return 5;
  if (v < 4398046511104)
    return 6;
  if (v < 562949953421312)
    return 7;
  if (v < 72057594037927940)
    return 8;
  return 9;
}
var init_utils6 = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/common/protobuf/utils.js"() {
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/common/protobuf/protobuf-writer.js
var GROWING_BUFFER_DEBUG_MESSAGE, RESERVED_LENGTH_BYTES, ProtobufWriter;
var init_protobuf_writer = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/common/protobuf/protobuf-writer.js"() {
    init_esm();
    init_utils6();
    GROWING_BUFFER_DEBUG_MESSAGE = "ProtobufWriter: estimated size was too small, growing buffer.";
    RESERVED_LENGTH_BYTES = 1;
    ProtobufWriter = class {
      _buffer;
      // Avoid using TextEncoder type. While the global is there on all supported runtimes, types may differ.
      _textEncoder;
      _dataView;
      pos = 0;
      constructor(estimatedSize = 65536) {
        this._buffer = new Uint8Array(estimatedSize);
        this._textEncoder = new TextEncoder();
        this._dataView = new DataView(this._buffer.buffer, this._buffer.byteOffset);
      }
      /**
       * Ensure buffer has capacity for at least size more bytes
       */
      _ensureCapacity(size) {
        const needed = this.pos + size;
        if (needed <= this._buffer.length) {
          return;
        }
        diag2.debug(GROWING_BUFFER_DEBUG_MESSAGE);
        let newSize = this._buffer.length * 2;
        while (newSize < needed) {
          newSize *= 2;
        }
        const newBuffer = new Uint8Array(newSize);
        newBuffer.set(this._buffer);
        this._buffer = newBuffer;
        this._dataView = new DataView(this._buffer.buffer, this._buffer.byteOffset);
      }
      /**
       * Get the written bytes as a Uint8Array
       */
      finish() {
        return this._buffer.subarray(0, this.pos);
      }
      /**
       * Insert placeholder for length. Update later with {@link finishLengthDelimited}
       * Returns the position where to write the length.
       */
      startLengthDelimited() {
        const lengthPos = this.pos;
        this._ensureCapacity(RESERVED_LENGTH_BYTES);
        this.pos += RESERVED_LENGTH_BYTES;
        return lengthPos;
      }
      /**
       * Write length varint at placeholder position and shift content forward if needed.
       * Most messages are small (< 128 bytes), so we reserve 1 byte and only shift
       * when the length needs more bytes.
       */
      finishLengthDelimited(pos, length) {
        const v = length >>> 0;
        const varintSize = estimateVarintSize(v);
        if (varintSize > RESERVED_LENGTH_BYTES) {
          const additionalBytes = varintSize - RESERVED_LENGTH_BYTES;
          this._ensureCapacity(additionalBytes);
          this._buffer.copyWithin(pos + varintSize, pos + RESERVED_LENGTH_BYTES, this.pos);
          this.pos += additionalBytes;
        }
        let writePos = pos;
        if (v < 128) {
          this._buffer[writePos] = v;
        } else if (v < 16384) {
          this._buffer[writePos++] = v & 127 | 128;
          this._buffer[writePos] = v >>> 7;
        } else if (v < 2097152) {
          this._buffer[writePos++] = v & 127 | 128;
          this._buffer[writePos++] = v >>> 7 & 127 | 128;
          this._buffer[writePos] = v >>> 14;
        } else if (v < 268435456) {
          this._buffer[writePos++] = v & 127 | 128;
          this._buffer[writePos++] = v >>> 7 & 127 | 128;
          this._buffer[writePos++] = v >>> 14 & 127 | 128;
          this._buffer[writePos] = v >>> 21;
        } else {
          this._buffer[writePos++] = v & 127 | 128;
          this._buffer[writePos++] = v >>> 7 & 127 | 128;
          this._buffer[writePos++] = v >>> 14 & 127 | 128;
          this._buffer[writePos++] = v >>> 21 & 127 | 128;
          this._buffer[writePos] = v >>> 28;
        }
      }
      /**
       * Write a sint32 value using zigzag encoding
       */
      writeSint32(value) {
        this.writeVarint((value << 1 ^ value >> 31) >>> 0);
      }
      /**
       * Write a signed 64-bit fixed integer (sfixed64) from a JS number.
       * Handles negative values via two's complement.
       */
      writeSfixed64(value) {
        let low;
        let high;
        if (value >= 0) {
          low = value >>> 0;
          high = value / 4294967296 >>> 0;
        } else {
          const abs = Math.abs(value);
          low = abs >>> 0;
          high = abs / 4294967296 >>> 0;
          low = ~low >>> 0;
          high = ~high >>> 0;
          low = low + 1 >>> 0;
          if (low === 0) {
            high = high + 1 >>> 0;
          }
        }
        this.writeFixed64(low, high);
      }
      /**
       * Write a varint (variable-length integer)
       */
      writeVarint(value) {
        this._ensureCapacity(estimateVarintSize(value));
        if (value >= 0 && value <= 4294967295) {
          let v = value >>> 0;
          while (v > 127) {
            this._buffer[this.pos++] = v & 127 | 128;
            v >>>= 7;
          }
          this._buffer[this.pos++] = v;
        } else {
          let low;
          let high;
          if (value >= 0) {
            low = value >>> 0;
            high = value / 4294967296 >>> 0;
          } else {
            const abs = Math.abs(value);
            low = abs >>> 0;
            high = abs / 4294967296 >>> 0;
            low = ~low >>> 0;
            high = ~high >>> 0;
            low = low + 1 >>> 0;
            if (low === 0) {
              high = high + 1 >>> 0;
            }
          }
          while (high > 0 || low > 127) {
            this._buffer[this.pos++] = low & 127 | 128;
            low = (low >>> 7 | high << 25) >>> 0;
            high >>>= 7;
          }
          this._buffer[this.pos++] = low & 127;
        }
      }
      /**
       * Write a 32-bit fixed integer (little-endian)
       */
      writeFixed32(value) {
        this._ensureCapacity(4);
        const v = value >>> 0;
        this._buffer[this.pos++] = v & 255;
        this._buffer[this.pos++] = v >>> 8 & 255;
        this._buffer[this.pos++] = v >>> 16 & 255;
        this._buffer[this.pos++] = v >>> 24 & 255;
      }
      /**
       * Write a 64-bit fixed integer (little-endian)
       * @param low - Low 32 bits
       * @param high - High 32 bits
       */
      writeFixed64(low, high) {
        this._ensureCapacity(8);
        const l = low >>> 0;
        const h = high >>> 0;
        this._buffer[this.pos++] = l & 255;
        this._buffer[this.pos++] = l >>> 8 & 255;
        this._buffer[this.pos++] = l >>> 16 & 255;
        this._buffer[this.pos++] = l >>> 24 & 255;
        this._buffer[this.pos++] = h & 255;
        this._buffer[this.pos++] = h >>> 8 & 255;
        this._buffer[this.pos++] = h >>> 16 & 255;
        this._buffer[this.pos++] = h >>> 24 & 255;
      }
      /**
       * Write length-delimited data (varint length + bytes)
       */
      writeBytes(bytes) {
        this.writeVarint(bytes.length);
        this._ensureCapacity(bytes.length);
        this._buffer.set(bytes, this.pos);
        this.pos += bytes.length;
      }
      /**
       * Write a field key (field number + wire type)
       */
      writeTag(fieldNumber, wireType) {
        this.writeVarint(fieldNumber << 3 | wireType);
      }
      /**
       * Write a double (64-bit IEEE 754)
       */
      writeDouble(value) {
        this._ensureCapacity(8);
        this._dataView.setFloat64(this.pos, value, true);
        this.pos += 8;
      }
      /**
       * Write a string as UTF-8 bytes (length-delimited)
       */
      writeString(str2) {
        let isAscii = true;
        const len = str2.length;
        for (let i = 0; i < len; i++) {
          if (str2.charCodeAt(i) > 127) {
            isAscii = false;
            break;
          }
        }
        if (isAscii) {
          this.writeVarint(len);
          this._ensureCapacity(len);
          for (let i = 0; i < len; i++) {
            this._buffer[this.pos++] = str2.charCodeAt(i);
          }
        } else {
          const bytes = this._textEncoder.encode(str2);
          this.writeBytes(bytes);
        }
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/common/hex-to-binary.js
function intValue(charCode) {
  if (charCode >= 48 && charCode <= 57) {
    return charCode - 48;
  }
  if (charCode >= 97 && charCode <= 102) {
    return charCode - 87;
  }
  return charCode - 55;
}
function hexToBinary(hexStr) {
  const buf = new Uint8Array(hexStr.length / 2);
  let offset = 0;
  for (let i = 0; i < hexStr.length; i += 2) {
    const hi = intValue(hexStr.charCodeAt(i));
    const lo = intValue(hexStr.charCodeAt(i + 1));
    buf[offset++] = hi << 4 | lo;
  }
  return buf;
}
var init_hex_to_binary = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/common/hex-to-binary.js"() {
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/common/protobuf/common-serializer.js
function writeHrTimeAsFixed64(serializer, hrTime2) {
  const seconds = hrTime2[0];
  const nanos = hrTime2[1];
  const nanosPerSecond = 1e9;
  const secondsLower16Bits = seconds & 65535;
  const secondsUpperBits = seconds / 65536 >>> 0;
  const nanosFromLower16Bits = secondsLower16Bits * nanosPerSecond;
  const nanosFromUpperBits = secondsUpperBits * nanosPerSecond;
  const lower16ContributionLow32 = nanosFromLower16Bits >>> 0;
  const lower16ContributionHigh32 = Math.floor(nanosFromLower16Bits / 4294967296);
  const upperBitsContributionLow32 = (nanosFromUpperBits & 65535) * 65536 >>> 0;
  const upperBitsContributionHigh32 = nanosFromUpperBits / 65536 >>> 0;
  const low32WithCarry = lower16ContributionLow32 + upperBitsContributionLow32 + nanos;
  const totalLow = low32WithCarry >>> 0;
  const carry = Math.floor(low32WithCarry / 4294967296);
  const totalHigh = lower16ContributionHigh32 + upperBitsContributionHigh32 + carry >>> 0;
  serializer.writeFixed64(totalLow, totalHigh);
}
function writeAttributes(writer, attributes, fieldNumber) {
  for (const key in attributes) {
    if (!Object.prototype.hasOwnProperty.call(attributes, key)) {
      continue;
    }
    const value = attributes[key];
    writer.writeTag(fieldNumber, 2);
    const kvStart = writer.startLengthDelimited();
    const startPos = writer.pos;
    writeKeyValue(writer, key, value);
    writer.finishLengthDelimited(kvStart, writer.pos - startPos);
  }
}
function writeKeyValue(writer, key, value) {
  writer.writeTag(1, 2);
  writer.writeString(key);
  writer.writeTag(2, 2);
  const valueStart = writer.startLengthDelimited();
  const startPos = writer.pos;
  writeAnyValue(writer, value);
  writer.finishLengthDelimited(valueStart, writer.pos - startPos);
}
function writeAnyValue(writer, value) {
  const t = typeof value;
  if (t === "string") {
    writer.writeTag(1, 2);
    writer.writeString(value);
  } else if (t === "boolean") {
    writer.writeTag(2, 0);
    writer.writeVarint(value ? 1 : 0);
  } else if (t === "number") {
    const numValue = value;
    if (Number.isInteger(numValue) && numValue >= MIN_64_BIT_INT && numValue < MAX_64_BIT_INT) {
      writer.writeTag(3, 0);
      writer.writeVarint(numValue);
    } else {
      writer.writeTag(4, 1);
      writer.writeDouble(numValue);
    }
  } else if (value instanceof Uint8Array) {
    writer.writeTag(7, 2);
    writer.writeBytes(value);
  } else if (Array.isArray(value)) {
    writer.writeTag(5, 2);
    const arrayStart = writer.startLengthDelimited();
    const arrayStartPos = writer.pos;
    for (const item of value) {
      writer.writeTag(1, 2);
      const itemStart = writer.startLengthDelimited();
      const itemStartPos = writer.pos;
      writeAnyValue(writer, item);
      writer.finishLengthDelimited(itemStart, writer.pos - itemStartPos);
    }
    writer.finishLengthDelimited(arrayStart, writer.pos - arrayStartPos);
  } else if (t === "object" && value != null) {
    writer.writeTag(6, 2);
    const kvlistStart = writer.startLengthDelimited();
    const kvlistStartPos = writer.pos;
    const obj = value;
    for (const k in obj) {
      if (!Object.prototype.hasOwnProperty.call(obj, k)) {
        continue;
      }
      const v = obj[k];
      writer.writeTag(1, 2);
      const kvStart = writer.startLengthDelimited();
      const kvStartPos = writer.pos;
      writer.writeTag(1, 2);
      writer.writeString(k);
      writer.writeTag(2, 2);
      const valueStart = writer.startLengthDelimited();
      const valueStartPos = writer.pos;
      writeAnyValue(writer, v);
      writer.finishLengthDelimited(valueStart, writer.pos - valueStartPos);
      writer.finishLengthDelimited(kvStart, writer.pos - kvStartPos);
    }
    writer.finishLengthDelimited(kvlistStart, writer.pos - kvlistStartPos);
  }
}
function writeInstrumentationScope(writer, scope, fieldNumber) {
  writer.writeTag(fieldNumber, 2);
  const start = writer.startLengthDelimited();
  const startPos = writer.pos;
  writer.writeTag(1, 2);
  writer.writeString(scope.name);
  if (scope.version) {
    writer.writeTag(2, 2);
    writer.writeString(scope.version);
  }
  if (scope.attributes) {
    writeAttributes(writer, scope.attributes, 3);
  }
  if (scope.droppedAttributesCount) {
    writer.writeTag(4, 0);
    writer.writeVarint(scope.droppedAttributesCount);
  }
  writer.finishLengthDelimited(start, writer.pos - startPos);
}
function writeResource(writer, resource, fieldNumber) {
  writer.writeTag(fieldNumber, 2);
  const resourceStart = writer.startLengthDelimited();
  const resourceStartPos = writer.pos;
  if (resource.attributes) {
    writeAttributes(writer, resource.attributes, 1);
  }
  writer.writeTag(2, 0);
  writer.writeVarint(0);
  writer.finishLengthDelimited(resourceStart, writer.pos - resourceStartPos);
}
var MIN_64_BIT_INT, MAX_64_BIT_INT;
var init_common_serializer = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/common/protobuf/common-serializer.js"() {
    MIN_64_BIT_INT = -(2 ** 63);
    MAX_64_BIT_INT = 2 ** 63;
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/common/protobuf/protobuf-size-estimator.js
function utf8ByteLength(str2) {
  const len = str2.length;
  let byteLen2 = 0;
  for (let i = 0; i < len; i++) {
    const code = str2.charCodeAt(i);
    if (code < 128) {
      byteLen2 += 1;
    } else if (code < 2048) {
      byteLen2 += 2;
    } else if (code < 55296 || code >= 57344) {
      byteLen2 += 3;
    } else {
      i++;
      byteLen2 += 4;
    }
  }
  return byteLen2;
}
var ProtobufSizeEstimator;
var init_protobuf_size_estimator = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/common/protobuf/protobuf-size-estimator.js"() {
    init_utils6();
    ProtobufSizeEstimator = class {
      pos = 0;
      startLengthDelimited() {
        return this.pos;
      }
      finishLengthDelimited(_, length) {
        this.pos += estimateVarintSize(length);
      }
      writeVarint(value) {
        this.pos += estimateVarintSize(value);
      }
      writeSint32(value) {
        this.pos += estimateVarintSize((value << 1 ^ value >> 31) >>> 0);
      }
      writeSfixed64(_value) {
        this.pos += 8;
      }
      writeFixed32(_value) {
        this.pos += 4;
      }
      writeFixed64(_low, _high) {
        this.pos += 8;
      }
      writeBytes(bytes) {
        this.pos += estimateVarintSize(bytes.length);
        this.pos += bytes.length;
      }
      writeTag(fieldNumber, wireType) {
        this.writeVarint(fieldNumber << 3 | wireType);
      }
      writeDouble(_value) {
        this.pos += 8;
      }
      writeString(str2) {
        const byteLen2 = utf8ByteLength(str2);
        this.pos += estimateVarintSize(byteLen2);
        this.pos += byteLen2;
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/logs/protobuf/logs-serializer.js
function serializeLogRecord(writer, logRecord) {
  const logStart = writer.startLengthDelimited();
  const logStartPos = writer.pos;
  writer.writeTag(1, 1);
  writeHrTimeAsFixed64(writer, logRecord.hrTime);
  if (logRecord.severityNumber !== void 0 && logRecord.severityNumber !== SeverityNumber.UNSPECIFIED) {
    writer.writeTag(2, 0);
    writer.writeVarint(logRecord.severityNumber);
  }
  if (logRecord.severityText) {
    writer.writeTag(3, 2);
    writer.writeString(logRecord.severityText);
  }
  if (logRecord.body !== void 0) {
    writer.writeTag(5, 2);
    const bodyStart = writer.startLengthDelimited();
    const bodyStartPos = writer.pos;
    writeAnyValue(writer, logRecord.body);
    writer.finishLengthDelimited(bodyStart, writer.pos - bodyStartPos);
  }
  if (logRecord.attributes) {
    writeAttributes(writer, logRecord.attributes, 6);
  }
  writer.writeTag(7, 0);
  writer.writeVarint(logRecord.droppedAttributesCount);
  if (logRecord.spanContext?.traceFlags) {
    writer.writeTag(8, 5);
    writer.writeFixed32(logRecord.spanContext.traceFlags);
  }
  if (logRecord.spanContext?.traceId) {
    writer.writeTag(9, 2);
    writer.writeBytes(hexToBinary(logRecord.spanContext.traceId));
  }
  if (logRecord.spanContext?.spanId) {
    writer.writeTag(10, 2);
    writer.writeBytes(hexToBinary(logRecord.spanContext.spanId));
  }
  writer.writeTag(11, 1);
  writeHrTimeAsFixed64(writer, logRecord.hrTimeObserved);
  if (logRecord.eventName) {
    writer.writeTag(12, 2);
    writer.writeString(logRecord.eventName);
  }
  writer.finishLengthDelimited(logStart, writer.pos - logStartPos);
}
function serializeScopeLogs(writer, scope, logRecords) {
  const scopeLogsStart = writer.startLengthDelimited();
  const scopeLogsStartPos = writer.pos;
  writeInstrumentationScope(writer, scope, 1);
  for (const logRecord of logRecords) {
    writer.writeTag(2, 2);
    serializeLogRecord(writer, logRecord);
  }
  if (scope.schemaUrl) {
    writer.writeTag(3, 2);
    writer.writeString(scope.schemaUrl);
  }
  writer.finishLengthDelimited(scopeLogsStart, writer.pos - scopeLogsStartPos);
}
function serializeResourceLogs(writer, resource, scopeMap) {
  const resourceLogsStart = writer.startLengthDelimited();
  const resourceLogsStartPos = writer.pos;
  writeResource(writer, resource, 1);
  for (const scopeLogs of scopeMap.values()) {
    writer.writeTag(2, 2);
    const scope = scopeLogs[0].instrumentationScope;
    serializeScopeLogs(writer, scope, scopeLogs);
  }
  if (resource.schemaUrl) {
    writer.writeTag(3, 2);
    writer.writeString(resource.schemaUrl);
  }
  writer.finishLengthDelimited(resourceLogsStart, writer.pos - resourceLogsStartPos);
}
function createResourceMap(logRecords) {
  const resourceMap = /* @__PURE__ */ new Map();
  for (const record of logRecords) {
    const resource = record.resource;
    const scope = record.instrumentationScope;
    let ismMap = resourceMap.get(resource);
    if (!ismMap) {
      ismMap = /* @__PURE__ */ new Map();
      resourceMap.set(resource, ismMap);
    }
    let records = ismMap.get(scope);
    if (!records) {
      records = [];
      ismMap.set(scope, records);
    }
    records.push(record);
  }
  return resourceMap;
}
function serializeLogsExportRequest(logRecords) {
  const resourceMap = createResourceMap(logRecords);
  const estimator = new ProtobufSizeEstimator();
  for (const [resource, scopeMap] of resourceMap) {
    estimator.writeTag(1, 2);
    serializeResourceLogs(estimator, resource, scopeMap);
  }
  const writer = new ProtobufWriter(estimator.pos);
  for (const [resource, scopeMap] of resourceMap) {
    writer.writeTag(1, 2);
    serializeResourceLogs(writer, resource, scopeMap);
  }
  return writer.finish();
}
var init_logs_serializer = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/logs/protobuf/logs-serializer.js"() {
    init_protobuf_writer();
    init_hex_to_binary();
    init_esm7();
    init_common_serializer();
    init_protobuf_size_estimator();
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/common/protobuf/protobuf-reader.js
var ProtobufReader;
var init_protobuf_reader = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/common/protobuf/protobuf-reader.js"() {
    ProtobufReader = class {
      pos = 0;
      _buf;
      _textDecoder;
      constructor(buf) {
        this._buf = buf;
        this._textDecoder = new TextDecoder();
      }
      isAtEnd() {
        return this.pos >= this._buf.length;
      }
      /** Read a varint and decode it as a tag, returning field number and wire type. */
      readTag() {
        const raw = this.readVarint();
        return { fieldNumber: raw >>> 3, wireType: raw & 7 };
      }
      /**
       * Read a base-128 varint.
       * Returns a JS `number`; precision above 2^53 is silently lost.
       * Throws if the buffer is truncated mid-varint.
       */
      readVarint() {
        let result = 0;
        let shift = 0;
        let terminated = false;
        while (this.pos < this._buf.length) {
          const b = this._buf[this.pos++];
          result += (b & 127) * Math.pow(2, shift);
          shift += 7;
          if ((b & 128) === 0) {
            terminated = true;
            break;
          }
        }
        if (!terminated) {
          throw new Error("Truncated buffer: unexpected end of data while reading varint");
        }
        return result;
      }
      /** Read a length-delimited byte sequence (bytes field or embedded message). */
      readBytes() {
        const len = this.readVarint();
        if (this.pos + len > this._buf.length) {
          throw new Error(`Truncated buffer: expected ${len} bytes at position ${this.pos}, but only ${this._buf.length - this.pos} available`);
        }
        const slice = this._buf.subarray(this.pos, this.pos + len);
        this.pos += len;
        return slice;
      }
      /** Read a length-delimited UTF-8 string. */
      readString() {
        return this._textDecoder.decode(this.readBytes());
      }
      /**
       * Skip an unknown field.
       * Handles wire types 0 (varint), 1 (64-bit), 2 (length-delimited),
       * and 5 (32-bit).
       *
       * Wire types 3 and 4 (start-group / end-group) are deprecated in proto3
       * and are not used by any OpenTelemetry proto definition. Encountering
       * them is treated as an error.
       */
      skip(wireType) {
        switch (wireType) {
          case 0:
            this.readVarint();
            break;
          case 1:
            this.pos += 8;
            break;
          case 2:
            this.readBytes();
            break;
          case 5:
            this.pos += 4;
            break;
          default:
            throw new Error(`Unknown wire type ${wireType}, cannot safely skip`);
        }
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/logs/protobuf/response-deserializer.js
function deserializePartialSuccess(data) {
  const reader = new ProtobufReader(data);
  const result = {};
  while (!reader.isAtEnd()) {
    const { fieldNumber, wireType } = reader.readTag();
    switch (fieldNumber) {
      case 1:
        if (wireType === 0) {
          result.rejectedLogRecords = reader.readVarint();
        } else {
          reader.skip(wireType);
        }
        break;
      case 2:
        if (wireType === 2) {
          result.errorMessage = reader.readString();
        } else {
          reader.skip(wireType);
        }
        break;
      default:
        reader.skip(wireType);
        break;
    }
  }
  return result;
}
function deserializeExportLogsServiceResponse(data) {
  const reader = new ProtobufReader(data);
  const result = {};
  while (!reader.isAtEnd()) {
    const { fieldNumber, wireType } = reader.readTag();
    switch (fieldNumber) {
      case 1:
        if (wireType === 2) {
          result.partialSuccess = deserializePartialSuccess(reader.readBytes());
        } else {
          reader.skip(wireType);
        }
        break;
      default:
        reader.skip(wireType);
        break;
    }
  }
  return result;
}
var init_response_deserializer = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/logs/protobuf/response-deserializer.js"() {
    init_protobuf_reader();
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/logs/protobuf/logs.js
var ProtobufLogsSerializer;
var init_logs3 = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/logs/protobuf/logs.js"() {
    init_logs_serializer();
    init_response_deserializer();
    ProtobufLogsSerializer = {
      serializeRequest: (arg) => {
        return serializeLogsExportRequest(arg);
      },
      deserializeResponse: (arg) => {
        return deserializeExportLogsServiceResponse(arg);
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/logs/protobuf/index.js
var init_protobuf = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/logs/protobuf/index.js"() {
    init_logs3();
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/metrics/protobuf/metrics-serializer.js
function serializeNumberDataPoint(writer, dataPoint, valueType) {
  const start = writer.startLengthDelimited();
  const startPos = writer.pos;
  writer.writeTag(2, 1);
  writeHrTimeAsFixed64(writer, dataPoint.startTime);
  writer.writeTag(3, 1);
  writeHrTimeAsFixed64(writer, dataPoint.endTime);
  if (valueType === ValueType.INT) {
    writer.writeTag(6, 1);
    writer.writeSfixed64(dataPoint.value);
  } else {
    writer.writeTag(4, 1);
    writer.writeDouble(dataPoint.value);
  }
  if (dataPoint.attributes) {
    writeAttributes(writer, dataPoint.attributes, 7);
  }
  writer.finishLengthDelimited(start, writer.pos - startPos);
}
function serializeHistogramDataPoint(writer, dataPoint) {
  const start = writer.startLengthDelimited();
  const startPos = writer.pos;
  const histogram = dataPoint.value;
  writer.writeTag(2, 1);
  writeHrTimeAsFixed64(writer, dataPoint.startTime);
  writer.writeTag(3, 1);
  writeHrTimeAsFixed64(writer, dataPoint.endTime);
  writer.writeTag(4, 1);
  writer.writeFixed64(histogram.count >>> 0, histogram.count / 4294967296 >>> 0);
  if (histogram.sum !== void 0) {
    writer.writeTag(5, 1);
    writer.writeDouble(histogram.sum);
  }
  if (histogram.buckets.counts.length > 0) {
    writer.writeTag(6, 2);
    const countsStart = writer.startLengthDelimited();
    const countsStartPos = writer.pos;
    for (const count of histogram.buckets.counts) {
      writer.writeFixed64(count >>> 0, count / 4294967296 >>> 0);
    }
    writer.finishLengthDelimited(countsStart, writer.pos - countsStartPos);
  }
  if (histogram.buckets.boundaries.length > 0) {
    writer.writeTag(7, 2);
    const boundsStart = writer.startLengthDelimited();
    const boundsStartPos = writer.pos;
    for (const bound of histogram.buckets.boundaries) {
      writer.writeDouble(bound);
    }
    writer.finishLengthDelimited(boundsStart, writer.pos - boundsStartPos);
  }
  if (dataPoint.attributes) {
    writeAttributes(writer, dataPoint.attributes, 9);
  }
  if (histogram.min !== void 0) {
    writer.writeTag(11, 1);
    writer.writeDouble(histogram.min);
  }
  if (histogram.max !== void 0) {
    writer.writeTag(12, 1);
    writer.writeDouble(histogram.max);
  }
  writer.finishLengthDelimited(start, writer.pos - startPos);
}
function serializeExponentialBuckets(writer, offset, bucketCounts) {
  const start = writer.startLengthDelimited();
  const startPos = writer.pos;
  if (offset !== 0) {
    writer.writeTag(1, 0);
    writer.writeSint32(offset);
  }
  if (bucketCounts.length > 0) {
    writer.writeTag(2, 2);
    const bcStart = writer.startLengthDelimited();
    const bcStartPos = writer.pos;
    for (const count of bucketCounts) {
      writer.writeVarint(count);
    }
    writer.finishLengthDelimited(bcStart, writer.pos - bcStartPos);
  }
  writer.finishLengthDelimited(start, writer.pos - startPos);
}
function serializeExponentialHistogramDataPoint(writer, dataPoint) {
  const start = writer.startLengthDelimited();
  const startPos = writer.pos;
  const histogram = dataPoint.value;
  if (dataPoint.attributes) {
    writeAttributes(writer, dataPoint.attributes, 1);
  }
  writer.writeTag(2, 1);
  writeHrTimeAsFixed64(writer, dataPoint.startTime);
  writer.writeTag(3, 1);
  writeHrTimeAsFixed64(writer, dataPoint.endTime);
  writer.writeTag(4, 1);
  writer.writeFixed64(histogram.count >>> 0, histogram.count / 4294967296 >>> 0);
  if (histogram.sum !== void 0) {
    writer.writeTag(5, 1);
    writer.writeDouble(histogram.sum);
  }
  if (histogram.scale !== 0) {
    writer.writeTag(6, 0);
    writer.writeSint32(histogram.scale);
  }
  writer.writeTag(7, 1);
  writer.writeFixed64(histogram.zeroCount >>> 0, histogram.zeroCount / 4294967296 >>> 0);
  writer.writeTag(8, 2);
  serializeExponentialBuckets(writer, histogram.positive.offset, histogram.positive.bucketCounts);
  writer.writeTag(9, 2);
  serializeExponentialBuckets(writer, histogram.negative.offset, histogram.negative.bucketCounts);
  if (histogram.min !== void 0) {
    writer.writeTag(12, 1);
    writer.writeDouble(histogram.min);
  }
  if (histogram.max !== void 0) {
    writer.writeTag(13, 1);
    writer.writeDouble(histogram.max);
  }
  writer.finishLengthDelimited(start, writer.pos - startPos);
}
function serializeMetric(writer, metricData) {
  const metricStart = writer.startLengthDelimited();
  const metricStartPos = writer.pos;
  writer.writeTag(1, 2);
  writer.writeString(metricData.descriptor.name);
  if (metricData.descriptor.description) {
    writer.writeTag(2, 2);
    writer.writeString(metricData.descriptor.description);
  }
  if (metricData.descriptor.unit) {
    writer.writeTag(3, 2);
    writer.writeString(metricData.descriptor.unit);
  }
  switch (metricData.dataPointType) {
    case DataPointType.GAUGE:
      writer.writeTag(5, 2);
      serializeGauge(writer, metricData);
      break;
    case DataPointType.SUM:
      writer.writeTag(7, 2);
      serializeSum(writer, metricData);
      break;
    case DataPointType.HISTOGRAM:
      writer.writeTag(9, 2);
      serializeHistogramMetric(writer, metricData);
      break;
    case DataPointType.EXPONENTIAL_HISTOGRAM:
      writer.writeTag(10, 2);
      serializeExponentialHistogramMetric(writer, metricData);
      break;
    default: {
      const _exhaustive = metricData;
      void _exhaustive;
    }
  }
  writer.finishLengthDelimited(metricStart, writer.pos - metricStartPos);
}
function serializeGauge(writer, metricData) {
  const start = writer.startLengthDelimited();
  const startPos = writer.pos;
  for (const dataPoint of metricData.dataPoints) {
    writer.writeTag(1, 2);
    serializeNumberDataPoint(writer, dataPoint, metricData.descriptor.valueType);
  }
  writer.finishLengthDelimited(start, writer.pos - startPos);
}
function serializeSum(writer, metricData) {
  const start = writer.startLengthDelimited();
  const startPos = writer.pos;
  for (const dataPoint of metricData.dataPoints) {
    writer.writeTag(1, 2);
    serializeNumberDataPoint(writer, dataPoint, metricData.descriptor.valueType);
  }
  const temporality = toProtoAggregationTemporality(metricData.aggregationTemporality);
  if (temporality !== 0) {
    writer.writeTag(2, 0);
    writer.writeVarint(temporality);
  }
  if (metricData.isMonotonic) {
    writer.writeTag(3, 0);
    writer.writeVarint(1);
  }
  writer.finishLengthDelimited(start, writer.pos - startPos);
}
function serializeHistogramMetric(writer, metricData) {
  const start = writer.startLengthDelimited();
  const startPos = writer.pos;
  for (const dataPoint of metricData.dataPoints) {
    writer.writeTag(1, 2);
    serializeHistogramDataPoint(writer, dataPoint);
  }
  const temporality = toProtoAggregationTemporality(metricData.aggregationTemporality);
  if (temporality !== 0) {
    writer.writeTag(2, 0);
    writer.writeVarint(temporality);
  }
  writer.finishLengthDelimited(start, writer.pos - startPos);
}
function serializeExponentialHistogramMetric(writer, metricData) {
  const start = writer.startLengthDelimited();
  const startPos = writer.pos;
  for (const dataPoint of metricData.dataPoints) {
    writer.writeTag(1, 2);
    serializeExponentialHistogramDataPoint(writer, dataPoint);
  }
  const temporality = toProtoAggregationTemporality(metricData.aggregationTemporality);
  if (temporality !== 0) {
    writer.writeTag(2, 0);
    writer.writeVarint(temporality);
  }
  writer.finishLengthDelimited(start, writer.pos - startPos);
}
function serializeScopeMetrics(writer, scopeMetrics) {
  const scopeStart = writer.startLengthDelimited();
  const scopeStartPos = writer.pos;
  writeInstrumentationScope(writer, scopeMetrics.scope, 1);
  for (const metric of scopeMetrics.metrics) {
    writer.writeTag(2, 2);
    serializeMetric(writer, metric);
  }
  if (scopeMetrics.scope.schemaUrl) {
    writer.writeTag(3, 2);
    writer.writeString(scopeMetrics.scope.schemaUrl);
  }
  writer.finishLengthDelimited(scopeStart, writer.pos - scopeStartPos);
}
function serializeResourceMetrics(writer, resourceMetrics) {
  const start = writer.startLengthDelimited();
  const startPos = writer.pos;
  writeResource(writer, resourceMetrics.resource, 1);
  for (const scopeMetrics of resourceMetrics.scopeMetrics) {
    writer.writeTag(2, 2);
    serializeScopeMetrics(writer, scopeMetrics);
  }
  if (resourceMetrics.resource.schemaUrl) {
    writer.writeTag(3, 2);
    writer.writeString(resourceMetrics.resource.schemaUrl);
  }
  writer.finishLengthDelimited(start, writer.pos - startPos);
}
function toProtoAggregationTemporality(temporality) {
  switch (temporality) {
    case AggregationTemporality.DELTA:
      return 1;
    case AggregationTemporality.CUMULATIVE:
      return 2;
    default:
      return 0;
  }
}
function serializeMetricsExportRequest(resourceMetrics) {
  const estimator = new ProtobufSizeEstimator();
  estimator.writeTag(1, 2);
  serializeResourceMetrics(estimator, resourceMetrics);
  const writer = new ProtobufWriter(estimator.pos);
  writer.writeTag(1, 2);
  serializeResourceMetrics(writer, resourceMetrics);
  return writer.finish();
}
var init_metrics_serializer = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/metrics/protobuf/metrics-serializer.js"() {
    init_esm();
    init_esm6();
    init_common_serializer();
    init_protobuf_size_estimator();
    init_protobuf_writer();
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/metrics/protobuf/response-deserializer.js
function deserializePartialSuccess2(data) {
  const reader = new ProtobufReader(data);
  const result = {};
  while (!reader.isAtEnd()) {
    const { fieldNumber, wireType } = reader.readTag();
    switch (fieldNumber) {
      case 1:
        if (wireType === 0) {
          result.rejectedDataPoints = reader.readVarint();
        } else {
          reader.skip(wireType);
        }
        break;
      case 2:
        if (wireType === 2) {
          result.errorMessage = reader.readString();
        } else {
          reader.skip(wireType);
        }
        break;
      default:
        reader.skip(wireType);
        break;
    }
  }
  return result;
}
function deserializeExportMetricsServiceResponse(data) {
  const reader = new ProtobufReader(data);
  const result = {};
  while (!reader.isAtEnd()) {
    const { fieldNumber, wireType } = reader.readTag();
    switch (fieldNumber) {
      case 1:
        if (wireType === 2) {
          result.partialSuccess = deserializePartialSuccess2(reader.readBytes());
        } else {
          reader.skip(wireType);
        }
        break;
      default:
        reader.skip(wireType);
        break;
    }
  }
  return result;
}
var init_response_deserializer2 = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/metrics/protobuf/response-deserializer.js"() {
    init_protobuf_reader();
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/metrics/protobuf/metrics.js
var ProtobufMetricsSerializer;
var init_metrics2 = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/metrics/protobuf/metrics.js"() {
    init_metrics_serializer();
    init_response_deserializer2();
    ProtobufMetricsSerializer = {
      serializeRequest: (arg) => {
        return serializeMetricsExportRequest(arg);
      },
      deserializeResponse: (arg) => {
        return deserializeExportMetricsServiceResponse(arg);
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/metrics/protobuf/index.js
var init_protobuf2 = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/metrics/protobuf/index.js"() {
    init_metrics2();
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/trace/protobuf/trace-serializer.js
function buildSpanFlags(traceFlags, isRemote) {
  let flags = traceFlags & 255 | SPAN_FLAGS_CONTEXT_HAS_IS_REMOTE_MASK;
  if (isRemote) {
    flags |= SPAN_FLAGS_CONTEXT_IS_REMOTE_MASK;
  }
  return flags;
}
function serializeStatus(writer, status) {
  const statusStart = writer.startLengthDelimited();
  const statusStartPos = writer.pos;
  if (status.message) {
    writer.writeTag(2, 2);
    writer.writeString(status.message);
  }
  writer.writeTag(3, 0);
  writer.writeVarint(status.code);
  writer.finishLengthDelimited(statusStart, writer.pos - statusStartPos);
}
function serializeEvent(writer, event) {
  const eventStart = writer.startLengthDelimited();
  const eventStartPos = writer.pos;
  writer.writeTag(1, 1);
  writeHrTimeAsFixed64(writer, event.time);
  writer.writeTag(2, 2);
  writer.writeString(event.name);
  if (event.attributes) {
    writeAttributes(writer, event.attributes, 3);
  }
  writer.writeTag(4, 0);
  writer.writeVarint(event.droppedAttributesCount || 0);
  writer.finishLengthDelimited(eventStart, writer.pos - eventStartPos);
}
function serializeLink(writer, link) {
  const linkStart = writer.startLengthDelimited();
  const linkStartPos = writer.pos;
  const context2 = link.context;
  writer.writeTag(1, 2);
  writer.writeBytes(hexToBinary(context2.traceId));
  writer.writeTag(2, 2);
  writer.writeBytes(hexToBinary(context2.spanId));
  const linkTraceState = context2.traceState?.serialize();
  if (linkTraceState) {
    writer.writeTag(3, 2);
    writer.writeString(linkTraceState);
  }
  if (link.attributes) {
    writeAttributes(writer, link.attributes, 4);
  }
  writer.writeTag(5, 0);
  writer.writeVarint(link.droppedAttributesCount || 0);
  const linkFlags = buildSpanFlags(context2.traceFlags, context2.isRemote);
  if (linkFlags) {
    writer.writeTag(6, 5);
    writer.writeFixed32(linkFlags);
  }
  writer.finishLengthDelimited(linkStart, writer.pos - linkStartPos);
}
function serializeSpan(writer, span) {
  const spanStart = writer.startLengthDelimited();
  const spanStartPos = writer.pos;
  const ctx = span.spanContext();
  writer.writeTag(1, 2);
  writer.writeBytes(hexToBinary(ctx.traceId));
  writer.writeTag(2, 2);
  writer.writeBytes(hexToBinary(ctx.spanId));
  const traceState = ctx.traceState?.serialize();
  if (traceState) {
    writer.writeTag(3, 2);
    writer.writeString(traceState);
  }
  if (span.parentSpanContext?.spanId) {
    writer.writeTag(4, 2);
    writer.writeBytes(hexToBinary(span.parentSpanContext.spanId));
  }
  writer.writeTag(5, 2);
  writer.writeString(span.name);
  const kind = span.kind == null ? 0 : span.kind + 1;
  if (kind !== 0) {
    writer.writeTag(6, 0);
    writer.writeVarint(kind);
  }
  writer.writeTag(7, 1);
  writeHrTimeAsFixed64(writer, span.startTime);
  writer.writeTag(8, 1);
  writeHrTimeAsFixed64(writer, span.endTime);
  if (span.attributes) {
    writeAttributes(writer, span.attributes, 9);
  }
  writer.writeTag(10, 0);
  writer.writeVarint(span.droppedAttributesCount);
  for (const event of span.events) {
    writer.writeTag(11, 2);
    serializeEvent(writer, event);
  }
  writer.writeTag(12, 0);
  writer.writeVarint(span.droppedEventsCount);
  for (const link of span.links) {
    writer.writeTag(13, 2);
    serializeLink(writer, link);
  }
  writer.writeTag(14, 0);
  writer.writeVarint(span.droppedLinksCount);
  writer.writeTag(15, 2);
  serializeStatus(writer, span.status);
  const flags = buildSpanFlags(ctx.traceFlags, span.parentSpanContext?.isRemote);
  if (flags) {
    writer.writeTag(16, 5);
    writer.writeFixed32(flags);
  }
  writer.finishLengthDelimited(spanStart, writer.pos - spanStartPos);
}
function serializeScopeSpans(writer, scope, spans) {
  const scopeSpansStart = writer.startLengthDelimited();
  const scopeSpansStartPos = writer.pos;
  writeInstrumentationScope(writer, scope, 1);
  for (const span of spans) {
    writer.writeTag(2, 2);
    serializeSpan(writer, span);
  }
  if (scope.schemaUrl) {
    writer.writeTag(3, 2);
    writer.writeString(scope.schemaUrl);
  }
  writer.finishLengthDelimited(scopeSpansStart, writer.pos - scopeSpansStartPos);
}
function serializeResourceSpans(writer, resource, scopeMap) {
  const resourceSpansStart = writer.startLengthDelimited();
  const resourceSpansStartPos = writer.pos;
  writeResource(writer, resource, 1);
  for (const scopeSpans of scopeMap.values()) {
    writer.writeTag(2, 2);
    const scope = scopeSpans[0].instrumentationScope;
    serializeScopeSpans(writer, scope, scopeSpans);
  }
  if (resource.schemaUrl) {
    writer.writeTag(3, 2);
    writer.writeString(resource.schemaUrl);
  }
  writer.finishLengthDelimited(resourceSpansStart, writer.pos - resourceSpansStartPos);
}
function createResourceMap2(spans) {
  const resourceMap = /* @__PURE__ */ new Map();
  for (const span of spans) {
    const resource = span.resource;
    const scope = span.instrumentationScope;
    let scopeMap = resourceMap.get(resource);
    if (!scopeMap) {
      scopeMap = /* @__PURE__ */ new Map();
      resourceMap.set(resource, scopeMap);
    }
    let records = scopeMap.get(scope);
    if (!records) {
      records = [];
      scopeMap.set(scope, records);
    }
    records.push(span);
  }
  return resourceMap;
}
function serializeTraceExportRequest(spans) {
  const resourceMap = createResourceMap2(spans);
  const estimator = new ProtobufSizeEstimator();
  for (const [resource, scopeMap] of resourceMap) {
    estimator.writeTag(1, 2);
    serializeResourceSpans(estimator, resource, scopeMap);
  }
  const writer = new ProtobufWriter(estimator.pos);
  for (const [resource, scopeMap] of resourceMap) {
    writer.writeTag(1, 2);
    serializeResourceSpans(writer, resource, scopeMap);
  }
  return writer.finish();
}
var SPAN_FLAGS_CONTEXT_HAS_IS_REMOTE_MASK, SPAN_FLAGS_CONTEXT_IS_REMOTE_MASK;
var init_trace_serializer = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/trace/protobuf/trace-serializer.js"() {
    init_protobuf_writer();
    init_hex_to_binary();
    init_common_serializer();
    init_protobuf_size_estimator();
    SPAN_FLAGS_CONTEXT_HAS_IS_REMOTE_MASK = 256;
    SPAN_FLAGS_CONTEXT_IS_REMOTE_MASK = 512;
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/trace/protobuf/response-deserializer.js
function deserializePartialSuccess3(data) {
  const reader = new ProtobufReader(data);
  const result = {};
  while (!reader.isAtEnd()) {
    const { fieldNumber, wireType } = reader.readTag();
    switch (fieldNumber) {
      case 1:
        if (wireType === 0) {
          result.rejectedSpans = reader.readVarint();
        } else {
          reader.skip(wireType);
        }
        break;
      case 2:
        if (wireType === 2) {
          result.errorMessage = reader.readString();
        } else {
          reader.skip(wireType);
        }
        break;
      default:
        reader.skip(wireType);
        break;
    }
  }
  return result;
}
function deserializeExportTraceServiceResponse(data) {
  const reader = new ProtobufReader(data);
  const result = {};
  while (!reader.isAtEnd()) {
    const { fieldNumber, wireType } = reader.readTag();
    switch (fieldNumber) {
      case 1:
        if (wireType === 2) {
          result.partialSuccess = deserializePartialSuccess3(reader.readBytes());
        } else {
          reader.skip(wireType);
        }
        break;
      default:
        reader.skip(wireType);
        break;
    }
  }
  return result;
}
var init_response_deserializer3 = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/trace/protobuf/response-deserializer.js"() {
    init_protobuf_reader();
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/trace/protobuf/trace.js
var ProtobufTraceSerializer;
var init_trace4 = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/trace/protobuf/trace.js"() {
    init_trace_serializer();
    init_response_deserializer3();
    ProtobufTraceSerializer = {
      serializeRequest: (arg) => {
        return serializeTraceExportRequest(arg);
      },
      deserializeResponse: (arg) => {
        return deserializeExportTraceServiceResponse(arg);
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/trace/protobuf/index.js
var init_protobuf3 = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/trace/protobuf/index.js"() {
    init_trace4();
  }
});

// node_modules/@opentelemetry/otlp-transformer/build/esm/index.js
var init_esm10 = __esm({
  "node_modules/@opentelemetry/otlp-transformer/build/esm/index.js"() {
    init_metrics();
    init_trace3();
    init_logs2();
    init_protobuf();
    init_protobuf2();
    init_protobuf3();
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/util.js
function validateAndNormalizeHeaders(partialHeaders) {
  const headers = {};
  Object.entries(partialHeaders ?? {}).forEach(([key, value]) => {
    if (typeof value !== "undefined") {
      headers[key] = String(value);
    } else {
      diag2.warn(`Header "${key}" has invalid value (${value}) and will be ignored`);
    }
  });
  return headers;
}
var init_util2 = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/util.js"() {
    init_esm();
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/otlp-http-configuration.js
function mergeHeaders(userProvidedHeaders, fallbackHeaders, defaultHeaders) {
  return async () => {
    const requiredHeaders = {
      ...await defaultHeaders()
    };
    const headers = {};
    if (fallbackHeaders != null) {
      Object.assign(headers, await fallbackHeaders());
    }
    if (userProvidedHeaders != null) {
      Object.assign(headers, validateAndNormalizeHeaders(await userProvidedHeaders()));
    }
    return Object.assign(headers, requiredHeaders);
  };
}
function validateUserProvidedUrl(url) {
  if (url == null) {
    return void 0;
  }
  try {
    const base = globalThis.location?.href;
    return new URL(url, base).href;
  } catch {
    throw new Error(`Configuration: Could not parse user-provided export URL: '${url}'`);
  }
}
function mergeOtlpHttpConfigurationWithDefaults(userProvidedConfiguration, fallbackConfiguration, defaultConfiguration) {
  return {
    ...mergeOtlpSharedConfigurationWithDefaults(userProvidedConfiguration, fallbackConfiguration, defaultConfiguration),
    headers: mergeHeaders(userProvidedConfiguration.headers, fallbackConfiguration.headers, defaultConfiguration.headers),
    url: validateUserProvidedUrl(userProvidedConfiguration.url) ?? fallbackConfiguration.url ?? defaultConfiguration.url
  };
}
function getHttpConfigurationDefaults(requiredHeaders, signalResourcePath) {
  return {
    ...getSharedConfigurationDefaults(),
    headers: async () => requiredHeaders,
    url: "http://localhost:4318/" + signalResourcePath
  };
}
var init_otlp_http_configuration = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/otlp-http-configuration.js"() {
    init_shared_configuration();
    init_util2();
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/otlp-node-http-configuration.js
function httpAgentFactoryFromOptions(options) {
  return async (protocol) => {
    const isInsecure = protocol === "http:";
    const module = isInsecure ? import("http") : import("https");
    const { Agent } = await module;
    if (isInsecure) {
      const { ca, cert, key, ...insecureOptions } = options;
      return new Agent(insecureOptions);
    }
    return new Agent(options);
  };
}
function mergeOtlpNodeHttpConfigurationWithDefaults(userProvidedConfiguration, fallbackConfiguration, defaultConfiguration) {
  return {
    ...mergeOtlpHttpConfigurationWithDefaults(userProvidedConfiguration, fallbackConfiguration, defaultConfiguration),
    agentFactory: userProvidedConfiguration.agentFactory ?? fallbackConfiguration.agentFactory ?? defaultConfiguration.agentFactory,
    userAgent: userProvidedConfiguration.userAgent
  };
}
function getNodeHttpConfigurationDefaults(requiredHeaders, signalResourcePath) {
  return {
    ...getHttpConfigurationDefaults(requiredHeaders, signalResourcePath),
    agentFactory: httpAgentFactoryFromOptions({ keepAlive: true })
  };
}
var init_otlp_node_http_configuration = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/otlp-node-http-configuration.js"() {
    init_otlp_http_configuration();
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/is-export-retryable.js
function isExportHTTPErrorRetryable(statusCode) {
  return statusCode === 429 || statusCode === 502 || statusCode === 503 || statusCode === 504;
}
function parseRetryAfterToMills(retryAfter) {
  if (retryAfter == null) {
    return void 0;
  }
  const seconds = Number.parseInt(retryAfter, 10);
  if (Number.isInteger(seconds)) {
    return seconds > 0 ? seconds * 1e3 : -1;
  }
  const delay = new Date(retryAfter).getTime() - Date.now();
  if (delay >= 0) {
    return delay;
  }
  return 0;
}
var init_is_export_retryable = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/is-export-retryable.js"() {
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/transport/http-transport-utils.js
import * as zlib from "zlib";
import { Readable } from "stream";
function sendWithHttp(request, url, headers, compression, userAgent, agent, data, timeoutMillis) {
  return new Promise((resolve3) => {
    const parsedUrl = new URL(url);
    if (userAgent) {
      headers["User-Agent"] = `${userAgent} ${DEFAULT_USER_AGENT}`;
    } else {
      headers["User-Agent"] = DEFAULT_USER_AGENT;
    }
    const options = {
      method: "POST",
      headers,
      agent
    };
    const req = request(parsedUrl, options, (res) => {
      const responseData = [];
      let responseSize = 0;
      res.on("data", (chunk) => {
        responseSize += chunk.length;
        if (responseSize > MAX_RESPONSE_BODY_SIZE) {
          const sizeError = new Error(`OTLP export response body exceeded size limit of ${MAX_RESPONSE_BODY_SIZE} bytes`);
          resolve3({ status: "failure", error: sizeError });
          res.destroy();
          return;
        }
        responseData.push(chunk);
      });
      res.on("end", () => {
        if (res.statusCode && res.statusCode <= 299) {
          resolve3({
            status: "success",
            data: Buffer.concat(responseData)
          });
        } else if (res.statusCode && isExportHTTPErrorRetryable(res.statusCode)) {
          resolve3({
            status: "retryable",
            retryInMillis: parseRetryAfterToMills(res.headers["retry-after"])
          });
        } else {
          const error = new OTLPExporterError(res.statusMessage, res.statusCode, Buffer.concat(responseData).toString());
          resolve3({
            status: "failure",
            error
          });
        }
      });
      res.on("error", (error) => {
        if (res.statusCode && res.statusCode <= 299) {
          resolve3({
            status: "success"
          });
        } else if (res.statusCode && isExportHTTPErrorRetryable(res.statusCode)) {
          resolve3({
            status: "retryable",
            error,
            retryInMillis: parseRetryAfterToMills(res.headers["retry-after"])
          });
        } else {
          resolve3({
            status: "failure",
            error
          });
        }
      });
    });
    req.setTimeout(timeoutMillis, () => {
      req.destroy();
      resolve3({
        status: "retryable",
        error: new Error("Request timed out")
      });
    });
    req.on("error", (error) => {
      if (isHttpTransportNetworkErrorRetryable(error)) {
        resolve3({
          status: "retryable",
          error
        });
      } else {
        resolve3({
          status: "failure",
          error
        });
      }
    });
    compressAndSend(req, compression, data, (error) => {
      resolve3({
        status: "failure",
        error
      });
    });
  });
}
function compressAndSend(req, compression, data, onError) {
  let dataStream = readableFromUint8Array(data);
  if (compression === "gzip") {
    req.setHeader("Content-Encoding", "gzip");
    dataStream = dataStream.on("error", onError).pipe(zlib.createGzip()).on("error", onError);
  }
  dataStream.pipe(req).on("error", onError);
}
function readableFromUint8Array(buff) {
  const readable = new Readable();
  readable.push(buff);
  readable.push(null);
  return readable;
}
function isHttpTransportNetworkErrorRetryable(error) {
  const RETRYABLE_NETWORK_ERROR_CODES = /* @__PURE__ */ new Set([
    "ECONNRESET",
    "ECONNREFUSED",
    "EPIPE",
    "ETIMEDOUT",
    "EAI_AGAIN",
    "ENOTFOUND",
    "ENETUNREACH",
    "EHOSTUNREACH"
  ]);
  if ("code" in error && typeof error.code === "string") {
    return RETRYABLE_NETWORK_ERROR_CODES.has(error.code);
  }
  return false;
}
var DEFAULT_USER_AGENT, MAX_RESPONSE_BODY_SIZE;
var init_http_transport_utils = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/transport/http-transport-utils.js"() {
    init_is_export_retryable();
    init_types4();
    init_version6();
    DEFAULT_USER_AGENT = `OTel-OTLP-Exporter-JavaScript/${VERSION6}`;
    MAX_RESPONSE_BODY_SIZE = 4 * 1024 * 1024;
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/transport/http-exporter-transport.js
async function requestFunctionFactory(protocol) {
  const module = protocol === "http:" ? import("http") : import("https");
  const { request } = await module;
  return request;
}
function createHttpExporterTransport(parameters) {
  return new HttpExporterTransport(parameters);
}
var HttpExporterTransport;
var init_http_exporter_transport = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/transport/http-exporter-transport.js"() {
    init_http_transport_utils();
    HttpExporterTransport = class {
      _utils = null;
      _parameters;
      constructor(parameters) {
        this._parameters = parameters;
      }
      async send(data, timeoutMillis) {
        const { agent, request } = await this._loadUtils();
        const headers = await this._parameters.headers();
        return sendWithHttp(request, this._parameters.url, headers, this._parameters.compression, this._parameters.userAgent, agent, data, timeoutMillis);
      }
      shutdown() {
      }
      async _loadUtils() {
        let utils = this._utils;
        if (utils === null) {
          const protocol = new URL(this._parameters.url).protocol;
          const [agent, request] = await Promise.all([
            this._parameters.agentFactory(protocol),
            requestFunctionFactory(protocol)
          ]);
          utils = this._utils = { agent, request };
        }
        return utils;
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/retrying-transport.js
function getJitter() {
  return Math.random() * (2 * JITTER) - JITTER;
}
function createRetryingTransport(options) {
  return new RetryingTransport(options.transport);
}
var MAX_ATTEMPTS, INITIAL_BACKOFF, MAX_BACKOFF, BACKOFF_MULTIPLIER, JITTER, RetryingTransport;
var init_retrying_transport = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/retrying-transport.js"() {
    init_esm();
    MAX_ATTEMPTS = 5;
    INITIAL_BACKOFF = 1e3;
    MAX_BACKOFF = 5e3;
    BACKOFF_MULTIPLIER = 1.5;
    JITTER = 0.2;
    RetryingTransport = class {
      _transport;
      constructor(transport) {
        this._transport = transport;
      }
      retry(data, timeoutMillis, inMillis) {
        return new Promise((resolve3, reject) => {
          setTimeout(() => {
            this._transport.send(data, timeoutMillis).then(resolve3, reject);
          }, inMillis);
        });
      }
      async send(data, timeoutMillis) {
        let attempts = MAX_ATTEMPTS;
        let nextBackoff = INITIAL_BACKOFF;
        const deadline = Date.now() + timeoutMillis;
        let result = await this._transport.send(data, timeoutMillis);
        while (result.status === "retryable" && attempts > 0) {
          attempts--;
          const backoff = Math.max(Math.min(nextBackoff * (1 + getJitter()), MAX_BACKOFF), 0);
          nextBackoff = nextBackoff * BACKOFF_MULTIPLIER;
          const retryInMillis = result.retryInMillis ?? backoff;
          const remainingTimeoutMillis = deadline - Date.now();
          if (retryInMillis > remainingTimeoutMillis) {
            diag2.info(`Export retry time ${Math.round(retryInMillis)}ms exceeds remaining timeout ${Math.round(remainingTimeoutMillis)}ms, not retrying further.`);
            return result;
          }
          diag2.verbose(`Scheduling export retry in ${Math.round(retryInMillis)}ms`);
          result = await this.retry(data, remainingTimeoutMillis, retryInMillis);
        }
        if (result.status === "success") {
          diag2.verbose(`Export succeeded after ${MAX_ATTEMPTS - attempts} retry attempts.`);
        } else if (result.status === "retryable") {
          diag2.info(`Export failed after maximum retry attempts (${MAX_ATTEMPTS}).`);
        } else {
          diag2.info(`Export failed with non-retryable error: ${result.error}`);
        }
        return result;
      }
      shutdown() {
        return this._transport.shutdown();
      }
    };
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/otlp-http-export-delegate.js
function createOtlpHttpExporterMetrics(metricsComponentType, exporterMetricsHelper, url, meterProvider) {
  return new ExporterMetrics({
    componentType: metricsComponentType,
    metricsHelper: exporterMetricsHelper,
    url,
    meterProvider,
    responseAttributesFromError: (error) => {
      if (!error) {
        return {
          [ATTR_HTTP_RESPONSE_STATUS_CODE]: 200
        };
      }
      if (!(error instanceof OTLPExporterError)) {
        return {};
      }
      return {
        [ATTR_HTTP_RESPONSE_STATUS_CODE]: error.code
      };
    }
  });
}
function createOtlpHttpExportDelegate(options, serializer, metricsComponentType, exporterMetricsHelper, meterProvider) {
  return createOtlpExportDelegate({
    transport: createRetryingTransport({
      transport: createHttpExporterTransport(options)
    }),
    serializer,
    promiseHandler: createBoundedQueueExportPromiseHandler(options),
    metrics: createOtlpHttpExporterMetrics(metricsComponentType, exporterMetricsHelper, options.url, meterProvider)
  }, { timeout: options.timeoutMillis });
}
var init_otlp_http_export_delegate = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/otlp-http-export-delegate.js"() {
    init_otlp_export_delegate();
    init_http_exporter_transport();
    init_bounded_queue_export_promise_handler();
    init_retrying_transport();
    init_types4();
    init_semconv5();
    init_ExporterMetrics();
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/shared-env-configuration.js
function parseAndValidateTimeoutFromEnv(timeoutEnvVar) {
  const envTimeout = getNumberFromEnv(timeoutEnvVar);
  if (envTimeout != null) {
    if (Number.isFinite(envTimeout) && envTimeout > 0) {
      return envTimeout;
    }
    diag2.warn(`Configuration: ${timeoutEnvVar} is invalid, expected number greater than 0 (actual: ${envTimeout})`);
  }
  return void 0;
}
function getTimeoutFromEnv(signalIdentifier) {
  const specificTimeout = parseAndValidateTimeoutFromEnv(`OTEL_EXPORTER_OTLP_${signalIdentifier}_TIMEOUT`);
  const nonSpecificTimeout = parseAndValidateTimeoutFromEnv("OTEL_EXPORTER_OTLP_TIMEOUT");
  return specificTimeout ?? nonSpecificTimeout;
}
function parseAndValidateCompressionFromEnv(compressionEnvVar) {
  const compression = getStringFromEnv(compressionEnvVar)?.trim();
  if (compression == null || compression === "none" || compression === "gzip") {
    return compression;
  }
  diag2.warn(`Configuration: ${compressionEnvVar} is invalid, expected 'none' or 'gzip' (actual: '${compression}')`);
  return void 0;
}
function getCompressionFromEnv(signalIdentifier) {
  const specificCompression = parseAndValidateCompressionFromEnv(`OTEL_EXPORTER_OTLP_${signalIdentifier}_COMPRESSION`);
  const nonSpecificCompression = parseAndValidateCompressionFromEnv("OTEL_EXPORTER_OTLP_COMPRESSION");
  return specificCompression ?? nonSpecificCompression;
}
function getSharedConfigurationFromEnvironment(signalIdentifier) {
  return {
    timeoutMillis: getTimeoutFromEnv(signalIdentifier),
    compression: getCompressionFromEnv(signalIdentifier)
  };
}
var init_shared_env_configuration = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/shared-env-configuration.js"() {
    init_esm3();
    init_esm();
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/otlp-node-http-env-configuration.js
import * as fs from "fs";
import * as path from "path";
function getStaticHeadersFromEnv(signalIdentifier) {
  const signalSpecificRawHeaders = getStringFromEnv(`OTEL_EXPORTER_OTLP_${signalIdentifier}_HEADERS`);
  const nonSignalSpecificRawHeaders = getStringFromEnv("OTEL_EXPORTER_OTLP_HEADERS");
  const signalSpecificHeaders = parseKeyPairsIntoRecord(signalSpecificRawHeaders);
  const nonSignalSpecificHeaders = parseKeyPairsIntoRecord(nonSignalSpecificRawHeaders);
  if (Object.keys(signalSpecificHeaders).length === 0 && Object.keys(nonSignalSpecificHeaders).length === 0) {
    return void 0;
  }
  return Object.assign({}, parseKeyPairsIntoRecord(nonSignalSpecificRawHeaders), parseKeyPairsIntoRecord(signalSpecificRawHeaders));
}
function appendRootPathToUrlIfNeeded(url) {
  try {
    const parsedUrl = new URL(url);
    return parsedUrl.toString();
  } catch {
    diag2.warn(`Configuration: Could not parse environment-provided export URL: '${url}', falling back to undefined`);
    return void 0;
  }
}
function appendResourcePathToUrl(url, path3) {
  try {
    new URL(url);
  } catch {
    diag2.warn(`Configuration: Could not parse environment-provided export URL: '${url}', falling back to undefined`);
    return void 0;
  }
  if (!url.endsWith("/")) {
    url = url + "/";
  }
  url += path3;
  try {
    new URL(url);
  } catch {
    diag2.warn(`Configuration: Provided URL appended with '${path3}' is not a valid URL, using 'undefined' instead of '${url}'`);
    return void 0;
  }
  return url;
}
function getNonSpecificUrlFromEnv(signalResourcePath) {
  const envUrl = getStringFromEnv("OTEL_EXPORTER_OTLP_ENDPOINT");
  if (envUrl === void 0) {
    return void 0;
  }
  return appendResourcePathToUrl(envUrl, signalResourcePath);
}
function getSpecificUrlFromEnv(signalIdentifier) {
  const envUrl = getStringFromEnv(`OTEL_EXPORTER_OTLP_${signalIdentifier}_ENDPOINT`);
  if (envUrl === void 0) {
    return void 0;
  }
  return appendRootPathToUrlIfNeeded(envUrl);
}
function readFileFromEnv(signalSpecificEnvVar, nonSignalSpecificEnvVar, warningMessage) {
  const signalSpecificPath = getStringFromEnv(signalSpecificEnvVar);
  const nonSignalSpecificPath = getStringFromEnv(nonSignalSpecificEnvVar);
  const filePath = signalSpecificPath ?? nonSignalSpecificPath;
  if (filePath != null) {
    try {
      return fs.readFileSync(path.resolve(process.cwd(), filePath));
    } catch {
      diag2.warn(warningMessage);
      return void 0;
    }
  } else {
    return void 0;
  }
}
function getClientCertificateFromEnv(signalIdentifier) {
  return readFileFromEnv(`OTEL_EXPORTER_OTLP_${signalIdentifier}_CLIENT_CERTIFICATE`, "OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE", "Failed to read client certificate chain file");
}
function getClientKeyFromEnv(signalIdentifier) {
  return readFileFromEnv(`OTEL_EXPORTER_OTLP_${signalIdentifier}_CLIENT_KEY`, "OTEL_EXPORTER_OTLP_CLIENT_KEY", "Failed to read client certificate private key file");
}
function getRootCertificateFromEnv(signalIdentifier) {
  return readFileFromEnv(`OTEL_EXPORTER_OTLP_${signalIdentifier}_CERTIFICATE`, "OTEL_EXPORTER_OTLP_CERTIFICATE", "Failed to read root certificate file");
}
function getNodeHttpConfigurationFromEnvironment(signalIdentifier, signalResourcePath) {
  return {
    ...getSharedConfigurationFromEnvironment(signalIdentifier),
    url: getSpecificUrlFromEnv(signalIdentifier) ?? getNonSpecificUrlFromEnv(signalResourcePath),
    headers: wrapStaticHeadersInFunction(getStaticHeadersFromEnv(signalIdentifier)),
    agentFactory: httpAgentFactoryFromOptions({
      keepAlive: true,
      ca: getRootCertificateFromEnv(signalIdentifier),
      cert: getClientCertificateFromEnv(signalIdentifier),
      key: getClientKeyFromEnv(signalIdentifier)
    })
  };
}
var init_otlp_node_http_env_configuration = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/otlp-node-http-env-configuration.js"() {
    init_esm3();
    init_esm();
    init_shared_env_configuration();
    init_shared_configuration();
    init_otlp_node_http_configuration();
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/convert-legacy-http-options.js
function convertLegacyHeaders(config) {
  if (typeof config.headers === "function") {
    return config.headers;
  }
  return wrapStaticHeadersInFunction(config.headers);
}
var init_convert_legacy_http_options = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/convert-legacy-http-options.js"() {
    init_shared_configuration();
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/convert-legacy-node-http-options.js
function convertLegacyAgentOptions(config) {
  if (typeof config.httpAgentOptions === "function") {
    return config.httpAgentOptions;
  }
  let legacy = config.httpAgentOptions;
  if (config.keepAlive != null) {
    legacy = { keepAlive: config.keepAlive, ...legacy };
  }
  if (legacy != null) {
    return httpAgentFactoryFromOptions(legacy);
  } else {
    return void 0;
  }
}
function convertLegacyHttpOptions(config, signalIdentifier, signalResourcePath, requiredHeaders) {
  if (config.metadata) {
    diag2.warn("Metadata cannot be set when using http");
  }
  return mergeOtlpNodeHttpConfigurationWithDefaults({
    url: config.url,
    headers: convertLegacyHeaders(config),
    concurrencyLimit: config.concurrencyLimit,
    timeoutMillis: config.timeoutMillis,
    compression: config.compression,
    agentFactory: convertLegacyAgentOptions(config),
    userAgent: config.userAgent
  }, getNodeHttpConfigurationFromEnvironment(signalIdentifier, signalResourcePath), getNodeHttpConfigurationDefaults(requiredHeaders, signalResourcePath));
}
var init_convert_legacy_node_http_options = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/configuration/convert-legacy-node-http-options.js"() {
    init_esm();
    init_otlp_node_http_configuration();
    init_index_node_http();
    init_otlp_node_http_env_configuration();
    init_convert_legacy_http_options();
  }
});

// node_modules/@opentelemetry/otlp-exporter-base/build/esm/index-node-http.js
var init_index_node_http = __esm({
  "node_modules/@opentelemetry/otlp-exporter-base/build/esm/index-node-http.js"() {
    init_otlp_node_http_configuration();
    init_otlp_http_export_delegate();
    init_convert_legacy_node_http_options();
  }
});

// node_modules/@opentelemetry/exporter-trace-otlp-proto/build/esm/semconv.js
var OTEL_COMPONENT_TYPE_VALUE_OTLP_HTTP_SPAN_EXPORTER;
var init_semconv6 = __esm({
  "node_modules/@opentelemetry/exporter-trace-otlp-proto/build/esm/semconv.js"() {
    OTEL_COMPONENT_TYPE_VALUE_OTLP_HTTP_SPAN_EXPORTER = "otlp_http_span_exporter";
  }
});

// node_modules/@opentelemetry/exporter-trace-otlp-proto/build/esm/platform/node/OTLPTraceExporter.js
var OTLPTraceExporter;
var init_OTLPTraceExporter = __esm({
  "node_modules/@opentelemetry/exporter-trace-otlp-proto/build/esm/platform/node/OTLPTraceExporter.js"() {
    init_esm9();
    init_esm10();
    init_index_node_http();
    init_semconv6();
    OTLPTraceExporter = class extends OTLPExporterBase {
      constructor(config = {}) {
        super(createOtlpHttpExportDelegate(convertLegacyHttpOptions(config, "TRACES", "v1/traces", {
          "Content-Type": "application/x-protobuf"
        }), ProtobufTraceSerializer, OTEL_COMPONENT_TYPE_VALUE_OTLP_HTTP_SPAN_EXPORTER, TraceExporterMetricsHelper, config.selfObsMeterProvider));
      }
    };
  }
});

// node_modules/@opentelemetry/exporter-trace-otlp-proto/build/esm/platform/node/index.js
var init_node4 = __esm({
  "node_modules/@opentelemetry/exporter-trace-otlp-proto/build/esm/platform/node/index.js"() {
    init_OTLPTraceExporter();
  }
});

// node_modules/@opentelemetry/exporter-trace-otlp-proto/build/esm/platform/index.js
var init_platform4 = __esm({
  "node_modules/@opentelemetry/exporter-trace-otlp-proto/build/esm/platform/index.js"() {
    init_node4();
  }
});

// node_modules/@opentelemetry/exporter-trace-otlp-proto/build/esm/index.js
var init_esm11 = __esm({
  "node_modules/@opentelemetry/exporter-trace-otlp-proto/build/esm/index.js"() {
    init_platform4();
  }
});

// node_modules/@opentelemetry/exporter-metrics-otlp-http/build/esm/OTLPMetricExporterOptions.js
var AggregationTemporalityPreference;
var init_OTLPMetricExporterOptions = __esm({
  "node_modules/@opentelemetry/exporter-metrics-otlp-http/build/esm/OTLPMetricExporterOptions.js"() {
    (function(AggregationTemporalityPreference2) {
      AggregationTemporalityPreference2[AggregationTemporalityPreference2["DELTA"] = 0] = "DELTA";
      AggregationTemporalityPreference2[AggregationTemporalityPreference2["CUMULATIVE"] = 1] = "CUMULATIVE";
      AggregationTemporalityPreference2[AggregationTemporalityPreference2["LOWMEMORY"] = 2] = "LOWMEMORY";
    })(AggregationTemporalityPreference || (AggregationTemporalityPreference = {}));
  }
});

// node_modules/@opentelemetry/exporter-metrics-otlp-http/build/esm/OTLPMetricExporterBase.js
function chooseTemporalitySelectorFromEnvironment() {
  const configuredTemporality = (getStringFromEnv("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE") ?? "cumulative").toLowerCase();
  if (configuredTemporality === "cumulative") {
    return CumulativeTemporalitySelector;
  }
  if (configuredTemporality === "delta") {
    return DeltaTemporalitySelector;
  }
  if (configuredTemporality === "lowmemory") {
    return LowMemoryTemporalitySelector;
  }
  diag2.warn(`OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE is set to '${configuredTemporality}', but only 'cumulative' and 'delta' are allowed. Using default ('cumulative') instead.`);
  return CumulativeTemporalitySelector;
}
function chooseTemporalitySelector(temporalityPreference) {
  if (temporalityPreference != null) {
    if (temporalityPreference === AggregationTemporalityPreference.DELTA) {
      return DeltaTemporalitySelector;
    } else if (temporalityPreference === AggregationTemporalityPreference.LOWMEMORY) {
      return LowMemoryTemporalitySelector;
    }
    return CumulativeTemporalitySelector;
  }
  return chooseTemporalitySelectorFromEnvironment();
}
function chooseAggregationSelector(config) {
  return config?.aggregationPreference ?? (() => DEFAULT_AGGREGATION2);
}
var CumulativeTemporalitySelector, DeltaTemporalitySelector, LowMemoryTemporalitySelector, DEFAULT_AGGREGATION2, OTLPMetricExporterBase;
var init_OTLPMetricExporterBase = __esm({
  "node_modules/@opentelemetry/exporter-metrics-otlp-http/build/esm/OTLPMetricExporterBase.js"() {
    init_esm3();
    init_esm6();
    init_OTLPMetricExporterOptions();
    init_esm9();
    init_esm();
    CumulativeTemporalitySelector = () => AggregationTemporality.CUMULATIVE;
    DeltaTemporalitySelector = (instrumentType) => {
      switch (instrumentType) {
        case InstrumentType.COUNTER:
        case InstrumentType.OBSERVABLE_COUNTER:
        case InstrumentType.GAUGE:
        case InstrumentType.HISTOGRAM:
        case InstrumentType.OBSERVABLE_GAUGE:
          return AggregationTemporality.DELTA;
        case InstrumentType.UP_DOWN_COUNTER:
        case InstrumentType.OBSERVABLE_UP_DOWN_COUNTER:
          return AggregationTemporality.CUMULATIVE;
      }
    };
    LowMemoryTemporalitySelector = (instrumentType) => {
      switch (instrumentType) {
        case InstrumentType.COUNTER:
        case InstrumentType.HISTOGRAM:
          return AggregationTemporality.DELTA;
        case InstrumentType.GAUGE:
        case InstrumentType.UP_DOWN_COUNTER:
        case InstrumentType.OBSERVABLE_UP_DOWN_COUNTER:
        case InstrumentType.OBSERVABLE_COUNTER:
        case InstrumentType.OBSERVABLE_GAUGE:
          return AggregationTemporality.CUMULATIVE;
      }
    };
    DEFAULT_AGGREGATION2 = Object.freeze({
      type: AggregationType.DEFAULT
    });
    OTLPMetricExporterBase = class extends OTLPExporterBase {
      _aggregationTemporalitySelector;
      _aggregationSelector;
      constructor(delegate, config) {
        super(delegate);
        this._aggregationSelector = chooseAggregationSelector(config);
        this._aggregationTemporalitySelector = chooseTemporalitySelector(config?.temporalityPreference);
      }
      selectAggregation(instrumentType) {
        return this._aggregationSelector(instrumentType);
      }
      selectAggregationTemporality(instrumentType) {
        return this._aggregationTemporalitySelector(instrumentType);
      }
    };
  }
});

// node_modules/@opentelemetry/exporter-metrics-otlp-http/build/esm/index.js
var init_esm12 = __esm({
  "node_modules/@opentelemetry/exporter-metrics-otlp-http/build/esm/index.js"() {
    init_OTLPMetricExporterBase();
  }
});

// node_modules/@opentelemetry/exporter-metrics-otlp-proto/build/esm/semconv.js
var OTEL_COMPONENT_TYPE_VALUE_OTLP_HTTP_METRIC_EXPORTER;
var init_semconv7 = __esm({
  "node_modules/@opentelemetry/exporter-metrics-otlp-proto/build/esm/semconv.js"() {
    OTEL_COMPONENT_TYPE_VALUE_OTLP_HTTP_METRIC_EXPORTER = "otlp_http_metric_exporter";
  }
});

// node_modules/@opentelemetry/exporter-metrics-otlp-proto/build/esm/platform/node/OTLPMetricExporter.js
var OTLPMetricExporter;
var init_OTLPMetricExporter = __esm({
  "node_modules/@opentelemetry/exporter-metrics-otlp-proto/build/esm/platform/node/OTLPMetricExporter.js"() {
    init_esm12();
    init_esm10();
    init_index_node_http();
    init_semconv7();
    OTLPMetricExporter = class extends OTLPMetricExporterBase {
      _url;
      constructor(config) {
        super(createOtlpHttpExportDelegate(convertLegacyHttpOptions(config ?? {}, "METRICS", "v1/metrics", {
          "Content-Type": "application/x-protobuf"
        }), ProtobufMetricsSerializer, OTEL_COMPONENT_TYPE_VALUE_OTLP_HTTP_METRIC_EXPORTER, MetricsExporterMetricsHelper, config?.selfObsMeterProvider), config);
        this._url = config?.url;
      }
      /**
       * Sets the meter provider to use to collect metrics for the exporter itself.
       * @experimental This method is experimental and is subject to breaking changes in minor releases.
       */
      setSelfObsMeterProvider(meterProvider) {
        this.setMetrics(createOtlpHttpExporterMetrics(OTEL_COMPONENT_TYPE_VALUE_OTLP_HTTP_METRIC_EXPORTER, MetricsExporterMetricsHelper, this._url, meterProvider));
      }
    };
  }
});

// node_modules/@opentelemetry/exporter-metrics-otlp-proto/build/esm/platform/node/index.js
var init_node5 = __esm({
  "node_modules/@opentelemetry/exporter-metrics-otlp-proto/build/esm/platform/node/index.js"() {
    init_OTLPMetricExporter();
  }
});

// node_modules/@opentelemetry/exporter-metrics-otlp-proto/build/esm/platform/index.js
var init_platform5 = __esm({
  "node_modules/@opentelemetry/exporter-metrics-otlp-proto/build/esm/platform/index.js"() {
    init_node5();
  }
});

// node_modules/@opentelemetry/exporter-metrics-otlp-proto/build/esm/index.js
var init_esm13 = __esm({
  "node_modules/@opentelemetry/exporter-metrics-otlp-proto/build/esm/index.js"() {
    init_platform5();
  }
});

// node_modules/@opentelemetry/exporter-logs-otlp-proto/build/esm/semconv.js
var OTEL_COMPONENT_TYPE_VALUE_OTLP_HTTP_LOG_EXPORTER;
var init_semconv8 = __esm({
  "node_modules/@opentelemetry/exporter-logs-otlp-proto/build/esm/semconv.js"() {
    OTEL_COMPONENT_TYPE_VALUE_OTLP_HTTP_LOG_EXPORTER = "otlp_http_log_exporter";
  }
});

// node_modules/@opentelemetry/exporter-logs-otlp-proto/build/esm/platform/node/OTLPLogExporter.js
var OTLPLogExporter;
var init_OTLPLogExporter = __esm({
  "node_modules/@opentelemetry/exporter-logs-otlp-proto/build/esm/platform/node/OTLPLogExporter.js"() {
    init_esm9();
    init_esm10();
    init_index_node_http();
    init_semconv8();
    OTLPLogExporter = class extends OTLPExporterBase {
      constructor(config = {}) {
        super(createOtlpHttpExportDelegate(convertLegacyHttpOptions(config, "LOGS", "v1/logs", {
          "Content-Type": "application/x-protobuf"
        }), ProtobufLogsSerializer, OTEL_COMPONENT_TYPE_VALUE_OTLP_HTTP_LOG_EXPORTER, LogsExporterMetricsHelper, config.selfObsMeterProvider));
      }
    };
  }
});

// node_modules/@opentelemetry/exporter-logs-otlp-proto/build/esm/platform/node/index.js
var init_node6 = __esm({
  "node_modules/@opentelemetry/exporter-logs-otlp-proto/build/esm/platform/node/index.js"() {
    init_OTLPLogExporter();
  }
});

// node_modules/@opentelemetry/exporter-logs-otlp-proto/build/esm/platform/index.js
var init_platform6 = __esm({
  "node_modules/@opentelemetry/exporter-logs-otlp-proto/build/esm/platform/index.js"() {
    init_node6();
  }
});

// node_modules/@opentelemetry/exporter-logs-otlp-proto/build/esm/index.js
var init_esm14 = __esm({
  "node_modules/@opentelemetry/exporter-logs-otlp-proto/build/esm/index.js"() {
    init_platform6();
  }
});

// src/otlpfile.ts
import * as fs2 from "node:fs";
import { homedir as osHomedir } from "node:os";
import * as path2 from "node:path";
function problemLine(p) {
  return `tevel-telemetry: telemetry config file ignored: ${p.path}: ${p.rule}
`;
}
function errCode(e) {
  return typeof e === "object" && e !== null && "code" in e ? String(e.code) : void 0;
}
function resolvePrefix(p, f = nodeOTLPFs) {
  let existing = path2.resolve(p);
  const tail = [];
  for (; ; ) {
    try {
      return path2.join(f.realpath(existing), ...tail);
    } catch (e) {
      if (errCode(e) !== "ENOENT") return void 0;
    }
    try {
      f.lstat(existing);
      return void 0;
    } catch {
    }
    const parent = path2.dirname(existing);
    if (parent === existing) return void 0;
    tail.unshift(path2.basename(existing));
    existing = parent;
  }
}
function otlpFilePath(env, f = nodeOTLPFs) {
  const xdg = env.XDG_CONFIG_HOME ?? "";
  if (path2.isAbsolute(xdg)) return path2.join(xdg, "shachar", "otlp.env");
  let home = env.HOME ?? "";
  if (home === "") home = f.homedir() ?? "";
  if (!path2.isAbsolute(home)) return "";
  const resolved = resolvePrefix(home, f);
  return resolved === void 0 ? "" : path2.join(resolved, ".config", "shachar", "otlp.env");
}
function preOpenRule(p, f) {
  let li;
  try {
    li = f.lstat(p);
  } catch (e) {
    return errCode(e) === "ENOENT" ? "missing" : RULE_UNREADABLE;
  }
  let regular = false;
  try {
    regular = f.stat(p).isFile();
  } catch {
    regular = false;
  }
  if (!regular) return RULE_NOT_REGULAR;
  if (li.isSymbolicLink()) return RULE_SYMLINK;
  return void 0;
}
function fileInfoRule(st, uid) {
  if (!st.isFile()) return RULE_NOT_REGULAR;
  if (uid === void 0 || st.uid !== uid) return RULE_OWNER;
  if ((st.mode & 63) !== 0) return RULE_MODE;
  if (st.size > MAX_OTLP_FILE_SIZE) return RULE_SIZE;
  return void 0;
}
function refused(p, rule) {
  return { path: p, problem: { path: p, rule } };
}
function readUpTo(fd, limit, f) {
  const buf = Buffer.alloc(limit);
  let n = 0;
  while (n < limit) {
    const got = f.read(fd, buf, n, limit - n);
    if (got === 0) break;
    n += got;
  }
  return buf.subarray(0, n);
}
function readOTLPFile(p, f = nodeOTLPFs) {
  if (p === "") return { path: "" };
  const pre = preOpenRule(p, f);
  if (pre === "missing") return { path: p };
  if (pre !== void 0) return refused(p, pre);
  let fd;
  try {
    const c = fs2.constants;
    fd = f.open(p, c.O_RDONLY | c.O_NOFOLLOW | c.O_NONBLOCK);
  } catch (e) {
    return refused(p, errCode(e) === "ELOOP" ? RULE_SYMLINK : RULE_UNREADABLE);
  }
  try {
    let data;
    try {
      const rule = fileInfoRule(f.fstat(fd), f.getuid());
      if (rule !== void 0) return refused(p, rule);
      data = readUpTo(fd, MAX_OTLP_FILE_SIZE + 1, f);
    } catch {
      return refused(p, RULE_UNREADABLE);
    }
    if (data.length > MAX_OTLP_FILE_SIZE) return refused(p, RULE_SIZE);
    const parsed = parseOTLPFile(data);
    return typeof parsed === "string" ? refused(p, parsed) : { path: p, values: parsed };
  } finally {
    try {
      f.close(fd);
    } catch {
    }
  }
}
function parseOTLPLine(line) {
  if (line.endsWith("\r")) return void 0;
  const t = line.replace(/^[ \t]+/, "");
  if (t === "" || t.startsWith("#")) return SKIP;
  const eq = line.indexOf("=");
  const k = eq < 0 ? "" : line.slice(0, eq);
  if (!OTLP_KEYS.includes(k)) return void 0;
  return [k, line.slice(eq + 1)];
}
function parseOTLPFile(data) {
  let text;
  try {
    text = UTF8.decode(data);
  } catch {
    return RULE_GRAMMAR;
  }
  const pairs = [];
  for (const line of text.split("\n")) {
    const p = parseOTLPLine(line);
    if (p === void 0) return RULE_GRAMMAR;
    if (p !== SKIP) pairs.push(p);
  }
  const values = {};
  for (const [k, v] of pairs) {
    if (Object.hasOwn(values, k)) return RULE_DUPLICATE_KEY;
    values[k] = v;
  }
  const h = values[OTLP_HEADERS];
  if (h !== void 0 && h !== "" && parseHeaders(h) === void 0) return RULE_HEADERS;
  const e = values[OTLP_ENDPOINT];
  if (h !== void 0 && h !== "" && e !== void 0 && e !== "" && !otlpEndpointProtected(e)) return RULE_CLEARTEXT_ENDPOINT;
  return values;
}
function asciiLower(s) {
  return s.replace(/[A-Z]/g, (c) => c.toLowerCase());
}
function otlpEndpointProtected(endpoint) {
  if (endpoint.length >= 8 && asciiLower(endpoint.slice(0, 8)) === "https://") return true;
  if (endpoint.length < 7 || asciiLower(endpoint.slice(0, 7)) !== "http://") return false;
  let authority = endpoint.slice(7);
  const cut = authority.search(/[/?#]/);
  if (cut >= 0) authority = authority.slice(0, cut);
  if (authority.includes("@")) return false;
  if (authority.startsWith("[::1]")) {
    const rest = authority.slice(5);
    return rest === "" || rest.startsWith(":");
  }
  const colon = authority.indexOf(":");
  const host = colon < 0 ? authority : authority.slice(0, colon);
  return asciiLower(host) === "localhost" || LOOPBACK_IPV4.test(host);
}
function resolveOTLP(env, file) {
  const pick = (key) => {
    const ev = env[key];
    if (ev !== void 0 && ev !== "") return { value: ev, source: "env" };
    const fv = file.values?.[key];
    if (fv !== void 0 && fv !== "") return { value: fv, source: "file" };
    return { value: "" };
  };
  const s = { endpoint: pick(OTLP_ENDPOINT), protocol: pick(OTLP_PROTOCOL), headers: pick(OTLP_HEADERS) };
  if (file.problem !== void 0) s.problem = file.problem;
  return s;
}
function withFileValues(env, s) {
  const out = { ...env };
  const keyed = [
    [OTLP_ENDPOINT, s.endpoint],
    [OTLP_PROTOCOL, s.protocol],
    [OTLP_HEADERS, s.headers]
  ];
  for (const [k, v] of keyed) if (v.source === "file") out[k] = v.value;
  return out;
}
function goTrimSpace(s) {
  return s.replace(GO_TRIM, "");
}
function pathUnescape(s) {
  if (!s.includes("%")) return s;
  const bytes = [];
  const raw = Buffer.from(s, "utf8");
  for (let i = 0; i < raw.length; i++) {
    const b = raw[i];
    if (b !== 37) {
      bytes.push(b);
      continue;
    }
    const hex = raw.subarray(i + 1, i + 3).toString("latin1");
    if (!HEX.test(hex)) return void 0;
    bytes.push(Number.parseInt(hex, 16));
    i += 2;
  }
  return Buffer.from(bytes).toString("utf8");
}
function parseHeaders(s) {
  const m = {};
  if (s === "") return m;
  for (const el of s.split(",")) {
    const eq = el.indexOf("=");
    if (eq < 0) return void 0;
    const key = pathUnescape(el.slice(0, eq));
    const val = pathUnescape(el.slice(eq + 1));
    if (key === void 0 || val === void 0) return void 0;
    const k = goTrimSpace(key);
    if (k === "") return void 0;
    m[k] = goTrimSpace(val);
  }
  return m;
}
function otlpSignalURL(endpoint, signal) {
  let u;
  try {
    u = new URL(endpoint);
  } catch {
    return void 0;
  }
  if (u.host === "") return void 0;
  u.pathname = path2.posix.join(u.pathname === "" ? "/" : u.pathname, "v1", signal);
  return u.toString();
}
function exporterOptions(s, env, signal) {
  const sig = signal.toUpperCase();
  const o = {};
  if (s.endpoint.source === "file" && !env[`OTEL_EXPORTER_OTLP_${sig}_ENDPOINT`]) {
    const url = otlpSignalURL(s.endpoint.value, signal);
    if (url !== void 0) o.url = url;
  }
  if (s.headers.source === "file" && !env[`OTEL_EXPORTER_OTLP_${sig}_HEADERS`]) {
    const h = parseHeaders(s.headers.value);
    if (h !== void 0) o.headers = h;
  }
  return o;
}
var OTLP_ENDPOINT, OTLP_PROTOCOL, OTLP_HEADERS, OTLP_KEYS, RULE_NOT_REGULAR, RULE_SYMLINK, RULE_OWNER, RULE_MODE, RULE_SIZE, RULE_GRAMMAR, RULE_DUPLICATE_KEY, RULE_HEADERS, RULE_CLEARTEXT_ENDPOINT, RULE_UNREADABLE, MAX_OTLP_FILE_SIZE, nodeOTLPFs, UTF8, SKIP, LOOPBACK_IPV4, HEX, GO_SPACE, GO_TRIM;
var init_otlpfile = __esm({
  "src/otlpfile.ts"() {
    "use strict";
    OTLP_ENDPOINT = "OTEL_EXPORTER_OTLP_ENDPOINT";
    OTLP_PROTOCOL = "OTEL_EXPORTER_OTLP_PROTOCOL";
    OTLP_HEADERS = "OTEL_EXPORTER_OTLP_HEADERS";
    OTLP_KEYS = [OTLP_ENDPOINT, OTLP_PROTOCOL, OTLP_HEADERS];
    RULE_NOT_REGULAR = "not-regular";
    RULE_SYMLINK = "symlink";
    RULE_OWNER = "owner";
    RULE_MODE = "mode";
    RULE_SIZE = "size";
    RULE_GRAMMAR = "grammar";
    RULE_DUPLICATE_KEY = "duplicate-key";
    RULE_HEADERS = "headers";
    RULE_CLEARTEXT_ENDPOINT = "cleartext-endpoint";
    RULE_UNREADABLE = "unreadable";
    MAX_OTLP_FILE_SIZE = 16384;
    nodeOTLPFs = {
      lstat: (p) => fs2.lstatSync(p),
      stat: (p) => fs2.statSync(p),
      realpath: (p) => fs2.realpathSync.native(p),
      open: (p, flags) => fs2.openSync(p, flags),
      fstat: (fd) => fs2.fstatSync(fd),
      read: (fd, buf, offset, length) => fs2.readSync(fd, buf, offset, length, null),
      close: (fd) => fs2.closeSync(fd),
      getuid: () => process.getuid?.(),
      homedir: () => {
        try {
          return osHomedir();
        } catch {
          return void 0;
        }
      }
    };
    UTF8 = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });
    SKIP = "skip";
    LOOPBACK_IPV4 = /^127(\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])){3}$/;
    HEX = /^[0-9A-Fa-f]{2}$/;
    GO_SPACE = "[\\t\\n\\v\\f\\r \\u0085\\u00A0\\u1680\\u2000-\\u200A\\u2028\\u2029\\u202F\\u205F\\u3000]";
    GO_TRIM = new RegExp(`^${GO_SPACE}+|${GO_SPACE}+$`, "gu");
  }
});

// src/otel.ts
function protocolProblem(s, filePath) {
  const proto = s.protocol.value.trim();
  if (proto === "" || proto === SUPPORTED_PROTOCOL) return void 0;
  if (s.protocol.source === "file") {
    return `${OTLP_PROTOCOL} from ${filePath} is not supported (only ${SUPPORTED_PROTOCOL})`;
  }
  return `${OTLP_PROTOCOL}=${proto} is not supported (only ${SUPPORTED_PROTOCOL})`;
}
function withBudget(p, ms) {
  return new Promise((resolve3) => {
    const timer = setTimeout(resolve3, ms);
    timer.unref();
    p.then(
      () => {
        clearTimeout(timer);
        resolve3();
      },
      () => {
        clearTimeout(timer);
        resolve3();
      }
    );
  });
}
function wrapMetricExporter(inner) {
  return {
    export(metrics, resultCallback) {
      inner.export(metrics, resultCallback);
    },
    forceFlush() {
      return inner.forceFlush();
    },
    shutdown() {
      return inner.shutdown();
    },
    selectAggregationTemporality(t) {
      return t === InstrumentType.OBSERVABLE_GAUGE ? AggregationTemporality.DELTA : AggregationTemporality.CUMULATIVE;
    }
  };
}
function otlpExporterConfig(o, signal) {
  const extra = o.otlp ? exporterOptions(o.otlp, o.env ?? process.env, signal) : {};
  return { timeoutMillis: EXPORT_TIMEOUT_MS, ...extra };
}
function spanProcessorsFor(o) {
  if (!o.signals.traces) return [];
  return [
    o.test ? new SimpleSpanProcessor2(o.test.spanExporter) : new BatchSpanProcessor2(new OTLPTraceExporter(otlpExporterConfig(o, "traces")))
  ];
}
function metricReaderFor(o) {
  if (!o.signals.metrics) return void 0;
  return new PeriodicExportingMetricReader({
    exporter: wrapMetricExporter(
      o.test ? o.test.metricExporter : new OTLPMetricExporter(otlpExporterConfig(o, "metrics"))
    ),
    exportIntervalMillis: o.test ? TEST_METRIC_INTERVAL_MS : METRIC_INTERVAL_MS,
    exportTimeoutMillis: EXPORT_TIMEOUT_MS
  });
}
function logProcessorsFor(o) {
  if (!o.signals.logs) return [];
  return [
    o.test ? new SimpleLogRecordProcessor({ exporter: o.test.logExporter }) : new BatchLogRecordProcessor({
      exporter: new OTLPLogExporter(otlpExporterConfig(o, "logs"))
    })
  ];
}
function createProviders(o) {
  const traceResource = resourceFromAttributes(o.traceResource);
  const metricResource = resourceFromAttributes(o.metricResource);
  const test = o.test;
  const tracerProvider = new BasicTracerProvider({
    resource: traceResource,
    spanProcessors: spanProcessorsFor(o),
    forceFlushTimeoutMillis: EXPORT_TIMEOUT_MS
  });
  const reader = metricReaderFor(o);
  const meterProvider = new MeterProvider({
    resource: metricResource,
    readers: reader ? [reader] : []
  });
  const loggerProvider = new LoggerProvider({ resource: traceResource, processors: logProcessorsFor(o) });
  const providers = {
    tracer: tracerProvider.getTracer(NAME),
    meter: meterProvider.getMeter(NAME),
    logger: loggerProvider.getLogger(NAME),
    async forceFlush(budgetMs) {
      await withBudget(
        Promise.allSettled([
          tracerProvider.forceFlush({ timeoutMillis: budgetMs }),
          meterProvider.forceFlush({ timeoutMillis: budgetMs }),
          loggerProvider.forceFlush({ timeoutMillis: budgetMs })
        ]),
        budgetMs
      );
    },
    async shutdown(budgetMs) {
      await withBudget(
        Promise.allSettled([
          tracerProvider.shutdown(),
          meterProvider.shutdown({ timeoutMillis: budgetMs }),
          loggerProvider.shutdown()
        ]),
        budgetMs
      );
    }
  };
  if (test && reader) {
    const r = reader;
    providers.collect = () => r.forceFlush();
  }
  return providers;
}
function createInstruments(meter) {
  return {
    tokenUsage: meter.createHistogram(M_TOKEN_USAGE, { unit: "{token}", valueType: ValueType.INT }),
    operationDuration: meter.createHistogram(M_OPERATION_DURATION, { unit: "s" }),
    toolCalls: meter.createCounter(M_TOOL_CALLS, { unit: "{call}" }),
    toolDuration: meter.createHistogram(M_TOOL_DURATION, { unit: "s" }),
    subagentCalls: meter.createCounter(M_SUBAGENT_CALLS, { unit: "{call}" }),
    invocations: meter.createCounter(M_INVOCATIONS, { unit: "{invocation}" }),
    inFlight: meter.createObservableGauge(M_TOOL_IN_FLIGHT, { unit: "s" }),
    workflowDuration: meter.createHistogram(M_WORKFLOW_DURATION, { unit: "s" }),
    stepDuration: meter.createHistogram(M_STEP_DURATION, { unit: "s" }),
    stepRounds: meter.createHistogram(M_STEP_ROUNDS, { unit: "{round}", valueType: ValueType.INT })
  };
}
function remoteParentContext(traceId, spanId) {
  return trace.setSpanContext(ROOT_CONTEXT, {
    traceId,
    spanId,
    traceFlags: TraceFlags.SAMPLED,
    isRemote: true
  });
}
function spanContextOf(span) {
  return trace.setSpan(ROOT_CONTEXT, span);
}
var NAME, EXPORT_TIMEOUT_MS, METRIC_INTERVAL_MS, TEST_METRIC_INTERVAL_MS, SUPPORTED_PROTOCOL;
var init_otel = __esm({
  "src/otel.ts"() {
    "use strict";
    init_esm();
    init_esm4();
    init_index_shim();
    init_esm6();
    init_esm8();
    init_esm11();
    init_esm13();
    init_esm14();
    init_attrs();
    init_otlpfile();
    NAME = "tevel-telemetry";
    EXPORT_TIMEOUT_MS = 1500;
    METRIC_INTERVAL_MS = 15e3;
    TEST_METRIC_INTERVAL_MS = 36e5;
    SUPPORTED_PROTOCOL = "http/protobuf";
  }
});

// src/tracker.ts
function isOutcome(v) {
  return v !== null && OUTCOMES.includes(v);
}
var OUTCOMES, PositionTracker;
var init_tracker = __esm({
  "src/tracker.ts"() {
    "use strict";
    init_attrs();
    init_contract();
    OUTCOMES = ["completed", "superseded", "blocked", "exhausted", "abandoned"];
    PositionTracker = class {
      _steps = [];
      _workflows = [];
      byMol = /* @__PURE__ */ new Map();
      rounds = /* @__PURE__ */ new Map();
      reports = 0;
      _current;
      finished = false;
      apply(r) {
        const events = [];
        const i = this.reports++;
        const split = splitPhase(r.phase);
        if (split === null) return events;
        const tok = parseDetail(r.detail);
        const outcome = isOutcome(tok.outcome) ? tok.outcome : "completed";
        if (tok.mol !== null && !this.byMol.has(tok.mol)) {
          const parent = this.resolve(tok.parent);
          const w = {
            index: this._workflows.length,
            mol: tok.mol,
            workflow: split.workflow,
            firstReport: i,
            start: r.time,
            parentStep: tok.parent,
            parent,
            endReport: null,
            outcome: null,
            steps: 0,
            end: null,
            closed: false,
            openAtEnd: false,
            domain: tok.domain,
            bead: tok.bead
          };
          this.byMol.set(tok.mol, w.index);
          this._workflows.push(w);
          events.push({ type: "workflowOpened", workflow: w.index });
        }
        if (split.step === "end") {
          this.endReport(i, r, tok, outcome, events);
        } else {
          this.stepReport(i, r, split, tok, events);
        }
        this.sweep(events);
        this._current = void 0;
        for (let s = this._steps.length - 1; s >= 0; s--) {
          if (this._steps[s].endReport === null && !this._steps[s].openAtEnd) {
            this._current = this._steps[s];
            break;
          }
        }
        return events;
      }
      close(end) {
        const events = [];
        if (this.finished) return events;
        this.finished = true;
        for (const s of this._steps) {
          if (s.endReport === null && !s.openAtEnd) {
            s.end = end;
            s.openAtEnd = true;
            events.push({ type: "stepClosed", step: s.index });
          }
        }
        this._current = void 0;
        for (let wi = this._workflows.length - 1; wi >= 0; wi--) {
          const w = this._workflows[wi];
          if (w.closed) continue;
          this.closeWorkflow(w);
          events.push({ type: "workflowClosed", workflow: wi });
        }
        return events;
      }
      current() {
        return this._current;
      }
      steps() {
        return this._steps;
      }
      workflows() {
        return this._workflows;
      }
      workflowOf(mol) {
        const i = this.byMol.get(mol);
        return i === void 0 ? void 0 : this._workflows[i];
      }
      // root: follow parents upward (step -> workflow -> that workflow's parent step -> ...)
      // to the top. `workflow` is the topmost workflow and `step` the step directly under it
      // on the path from the argument; a mol-less step (or one whose workflow is unknown)
      // returns {step} alone.
      root(step2) {
        let cur = step2;
        let top;
        const seen = /* @__PURE__ */ new Set();
        let parent = step2.parent;
        while (parent.kind === "workflow" && !seen.has(parent.mol)) {
          seen.add(parent.mol);
          const w = this.workflowOf(parent.mol);
          if (w === void 0) break;
          top = w;
          if (w.parent.kind === "step") cur = this._steps[w.parent.step];
          parent = w.parent.kind === "worker" ? w.parent : w.parent.kind === "step" ? cur.parent : w.parent;
        }
        return top === void 0 ? { step: cur } : { workflow: top, step: cur };
      }
      stepDurationPoint(s, openAtEndOutcome) {
        return {
          name: M_STEP_DURATION,
          attrs: {
            [WORKFLOW]: s.workflow,
            [WORKFLOW_STEP]: s.step,
            [OUTCOME]: s.openAtEnd ? openAtEndOutcome : "ok"
          },
          value: ((s.end ?? s.start) - s.start) / 1e3
        };
      }
      workflowDurationPoint(w) {
        return {
          name: M_WORKFLOW_DURATION,
          attrs: { [WORKFLOW]: w.workflow, [OUTCOME]: w.outcome ?? "abandoned" },
          value: ((w.end ?? w.start) - w.start) / 1e3
        };
      }
      roundsPoints() {
        const order = [];
        const max = /* @__PURE__ */ new Map();
        const first = /* @__PURE__ */ new Map();
        for (const s of this._steps) {
          const k = `${s.workflow}.${s.step}\0${s.arm ?? ""}`;
          if (!max.has(k)) {
            order.push(k);
            first.set(k, s);
          }
          max.set(k, Math.max(max.get(k) ?? 0, s.round));
        }
        return order.map((k) => {
          const s = first.get(k);
          return {
            name: M_STEP_ROUNDS,
            attrs: { [WORKFLOW]: s.workflow, [WORKFLOW_STEP]: s.step },
            value: max.get(k)
          };
        });
      }
      // resolve: the latest existing step whose bead (step token) is p, else an existing
      // workflow with mol p, else the worker. Runs before the new workflow registers.
      resolve(p) {
        if (p === null) return { kind: "worker" };
        for (let s = this._steps.length - 1; s >= 0; s--) {
          if (this._steps[s].bead === p) return { kind: "step", step: s };
        }
        if (this.byMol.has(p)) return { kind: "workflow", mol: p };
        return { kind: "worker" };
      }
      endStep(s, i, time, events) {
        s.endReport = i;
        s.end = time;
        events.push({ type: "stepClosed", step: s.index });
      }
      endReport(i, r, tok, outcome, events) {
        const { mol, arm } = tok;
        if (mol === null) return;
        for (const s of this._steps) {
          if (this.isOpen(s) && s.mol === mol && (arm === null || s.arm === arm)) this.endStep(s, i, r.time, events);
        }
        if (arm === null) this.endWorkflow(this._workflows[this.byMol.get(mol)], i, r.time, outcome, events);
      }
      // An explicit end report: the first one sets the workflow's end and outcome.
      endWorkflow(w, i, time, outcome, events) {
        if (w.endReport !== null) return;
        w.endReport = i;
        w.end = time;
        w.outcome = outcome;
        if (w.closed) return;
        w.closed = true;
        events.push({ type: "workflowClosed", workflow: w.index });
      }
      isOpen(s) {
        return s.endReport === null && !s.openAtEnd;
      }
      stepReport(i, r, split, tok, events) {
        const { workflow, step: step2 } = split;
        for (const s of this._steps) {
          if (this.isOpen(s) && this.stepEndsOn(s, tok.mol, tok.arm)) {
            this.endStep(s, i, r.time, events);
          }
        }
        const key = `${r.phase}\0${tok.arm ?? ""}`;
        const round = (this.rounds.get(key) ?? 0) + 1;
        this.rounds.set(key, round);
        let parent = { kind: "worker" };
        if (tok.mol !== null) {
          parent = { kind: "workflow", mol: tok.mol };
          this._workflows[this.byMol.get(tok.mol)].steps++;
        }
        const node = {
          index: this._steps.length,
          report: i,
          seq: r.seq,
          workflow,
          step: step2,
          round,
          arm: tok.arm,
          bead: tok.step,
          mol: tok.mol,
          domain: tok.domain,
          beadToken: tok.bead,
          parent,
          start: r.time,
          end: null,
          endReport: null,
          openAtEnd: false
        };
        this._steps.push(node);
        events.push({ type: "stepOpened", step: node.index });
      }
      stepEndsOn(s, mol, arm) {
        if (mol === null) return s.mol === null && s.arm === arm;
        if (s.mol === mol) return s.arm === arm;
        return !this.descends(mol, s);
      }
      // descends: whether workflow mol runs inside step s (walk up from mol).
      descends(mol, s) {
        const visited = /* @__PURE__ */ new Set();
        let m = mol;
        while (typeof m === "string" && !visited.has(m)) {
          visited.add(m);
          m = this.descendsStep(m, s);
        }
        return m === true;
      }
      // One step of descends: true/false when decided at workflow m, else the next mol up.
      descendsStep(m, s) {
        const wi = this.byMol.get(m);
        if (wi === void 0) return false;
        const p = this._workflows[wi].parent;
        if (p.kind === "worker") return false;
        const sameMol = (x) => s.mol !== null && x === s.mol;
        if (p.kind === "workflow") return sameMol(p.mol) || p.mol;
        const pStep = this._steps[p.step];
        if (pStep === s || sameMol(pStep.mol)) return true;
        return pStep.mol ?? false;
      }
      isChildOf(c, mol) {
        if (c.parent.kind === "workflow") return c.parent.mol === mol;
        if (c.parent.kind === "step") return this._steps[c.parent.step].mol === mol;
        return false;
      }
      // Close workflow w as abandoned at the latest end of its own steps and direct
      // child workflows (its start when none); openAtEnd when any of those is.
      closeWorkflow(w) {
        w.closed = true;
        w.openAtEnd = false;
        if (w.endReport !== null) return;
        w.outcome = "abandoned";
        let end = w.start;
        let seen = false;
        const take = (e, open) => {
          if (e === null) return;
          if (!seen || e > end) end = e;
          seen = true;
          w.openAtEnd = w.openAtEnd || open;
        };
        for (const s of this._steps) if (s.mol === w.mol) take(s.end, s.openAtEnd);
        for (const c of this._workflows) {
          if (c.index > w.index && this.isChildOf(c, w.mol)) take(c.end, c.openAtEnd);
        }
        w.end = end;
      }
      sweep(events) {
        for (let wi = this._workflows.length - 1; wi >= 0; wi--) {
          const w = this._workflows[wi];
          if (w.closed || w.endReport !== null || w.steps < 1) continue;
          const openStep = this._steps.some((s) => s.mol === w.mol && s.endReport === null && !s.openAtEnd);
          if (openStep) continue;
          const openChild = this._workflows.some((c) => !c.closed && this.isChildOf(c, w.mol));
          if (openChild) continue;
          this.closeWorkflow(w);
          events.push({ type: "workflowClosed", workflow: wi });
        }
      }
    };
  }
});

// src/usage.ts
function nonNegInt(n) {
  return typeof n === "number" && Number.isFinite(n) && n >= 0 ? Math.trunc(n) : 0;
}
function nonNegIntOr0(v) {
  return typeof v === "number" && Number.isInteger(v) && v >= 0 ? v : 0;
}
function isRecord(v) {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}
function shortString(v) {
  return typeof v === "string" && Buffer.byteLength(v, "utf8") <= MAX_STR_BYTES;
}
function normalizeUsage(u) {
  const r = isRecord(u) ? u : {};
  return {
    input: nonNegInt(r.input),
    output: nonNegInt(r.output),
    cacheRead: nonNegInt(r.cacheRead),
    cacheWrite: nonNegInt(r.cacheWrite),
    reasoning: nonNegInt(r.reasoning)
  };
}
function subagentKey(e) {
  return [e.workflow, e.step, e.round === void 0 ? "" : String(e.round), e.arm, e.persona].join("|");
}
function isPosInt(v) {
  return typeof v === "number" && Number.isInteger(v) && v > 0;
}
function parseSubagent(e) {
  if (!isRecord(e)) return null;
  if (!shortString(e.workflow) || !shortString(e.step) || !shortString(e.arm) || !shortString(e.persona)) return null;
  if (!isPosInt(e.count)) return null;
  const entry = { workflow: e.workflow, step: e.step, arm: e.arm, persona: e.persona, count: e.count };
  if (e.round === void 0) return entry;
  if (!isPosInt(e.round)) return null;
  entry.round = e.round;
  return entry;
}
function parseSubagents(v) {
  if (!Array.isArray(v)) return [];
  const out = [];
  for (const e of v) {
    const entry = parseSubagent(e);
    if (entry !== null) out.push(entry);
  }
  return out;
}
function parseSinkLine(text) {
  let v;
  try {
    v = JSON.parse(text);
  } catch {
    return null;
  }
  if (!isRecord(v)) return null;
  const s = (x) => shortString(x) ? x : "";
  const n = nonNegIntOr0;
  return {
    persona: s(v.persona),
    provider: s(v.provider),
    request_model: s(v.request_model),
    response_model: s(v.response_model),
    effort: s(v.effort),
    input: n(v.input),
    output: n(v.output),
    cache_read: n(v.cache_read),
    cache_write: n(v.cache_write),
    reasoning: n(v.reasoning),
    total_input: n(v.total_input),
    total_output: n(v.total_output),
    chat_calls: n(v.chat_calls),
    tool_calls: n(v.tool_calls),
    subagent_calls: n(v.subagent_calls),
    subagents: parseSubagents(v.subagents)
  };
}
function childOutcome(el) {
  if (el.interrupted === true) return "interrupted";
  return el.exitCode === 0 ? "ok" : "error";
}
function degradedChild(el) {
  if (!isRecord(el) || typeof el.agent !== "string") return null;
  const u = isRecord(el.usage) ? el.usage : {};
  const c = {
    agent: shortString(el.agent) ? el.agent : "subagent",
    usage: normalizeUsage(u),
    turns: nonNegIntOr0(u.turns),
    toolCalls: Array.isArray(el.toolCalls) ? el.toolCalls.length : 0,
    outcome: childOutcome(el)
  };
  if (shortString(el.model)) c.model = el.model;
  if (shortString(el.requestedModel)) c.requestedModel = el.requestedModel;
  if (shortString(el.thinking)) c.thinking = el.thinking;
  return c;
}
function degradedChildren(details) {
  if (!isRecord(details) || !Array.isArray(details.results)) return [];
  const out = [];
  for (const el of details.results) {
    const c = degradedChild(el);
    if (c !== null) out.push(c);
  }
  return out;
}
var RollUp;
var init_usage = __esm({
  "src/usage.ts"() {
    "use strict";
    init_attrs();
    RollUp = class {
      #own = { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, reasoning: 0 };
      #childInput = 0;
      #childOutput = 0;
      #chatCalls = 0;
      #toolCalls = 0;
      #subagentCalls = 0;
      #last = {};
      #subagents = /* @__PURE__ */ new Map();
      addChat(u, info) {
        this.#own.input += u.input;
        this.#own.output += u.output;
        this.#own.cacheRead += u.cacheRead;
        this.#own.cacheWrite += u.cacheWrite;
        this.#own.reasoning += u.reasoning;
        this.#chatCalls++;
        const next = { ...this.#last };
        for (const k of ["provider", "requestModel", "responseModel", "effort"]) {
          if (info[k] !== void 0) next[k] = info[k];
        }
        this.#last = next;
      }
      addToolCall() {
        this.#toolCalls++;
      }
      addChild(line, spawn) {
        this.#childInput += line.total_input;
        this.#childOutput += line.total_output;
        this.#subagentCalls++;
        this.addSubagent({ ...spawn, persona: line.persona }, 1);
        for (const e of line.subagents) this.addSubagent(e, e.count);
      }
      addDegraded(c, spawn) {
        this.#childInput += c.usage.input;
        this.#childOutput += c.usage.output;
        this.#subagentCalls++;
        this.addSubagent({ ...spawn, persona: c.agent }, 1);
      }
      addSubagent(key, n) {
        const k = subagentKey(key);
        const cur = this.#subagents.get(k);
        if (cur) {
          cur.count += n;
          return;
        }
        const e = { workflow: key.workflow, step: key.step, arm: key.arm, persona: key.persona, count: n };
        if (key.round !== void 0) e.round = key.round;
        this.#subagents.set(k, e);
      }
      own() {
        return { ...this.#own };
      }
      totalInput() {
        return this.#own.input + this.#childInput;
      }
      totalOutput() {
        return this.#own.output + this.#childOutput;
      }
      get chatCalls() {
        return this.#chatCalls;
      }
      get toolCalls() {
        return this.#toolCalls;
      }
      get subagentCalls() {
        return this.#subagentCalls;
      }
      subagents() {
        return [...this.#subagents.values()].map((e) => ({ ...e }));
      }
      toSinkLine(persona) {
        return {
          persona,
          provider: this.#last.provider ?? "",
          request_model: this.#last.requestModel ?? "",
          response_model: this.#last.responseModel ?? "",
          effort: this.#last.effort ?? "",
          input: this.#own.input,
          output: this.#own.output,
          cache_read: this.#own.cacheRead,
          cache_write: this.#own.cacheWrite,
          reasoning: this.#own.reasoning,
          total_input: this.totalInput(),
          total_output: this.totalOutput(),
          chat_calls: this.#chatCalls,
          tool_calls: this.#toolCalls,
          subagent_calls: this.#subagentCalls,
          subagents: this.subagents()
        };
      }
      toUsageFile(persona, harnessName, harnessVersion2) {
        const out = { persona };
        if (this.#last.provider !== void 0) out.provider = this.#last.provider;
        if (this.#last.requestModel !== void 0) out.request_model = this.#last.requestModel;
        if (this.#last.responseModel !== void 0) out.response_model = this.#last.responseModel;
        if (this.#last.effort !== void 0) out.effort = this.#last.effort;
        out.input_tokens = this.#own.input;
        out.output_tokens = this.#own.output;
        out.cache_read_tokens = this.#own.cacheRead;
        out.cache_write_tokens = this.#own.cacheWrite;
        out.reasoning_tokens = this.#own.reasoning;
        out.total_input_tokens = this.totalInput();
        out.total_output_tokens = this.totalOutput();
        out.chat_calls = this.#chatCalls;
        out.tool_calls = this.#toolCalls;
        out.subagent_calls = this.#subagentCalls;
        out.subagents = this.subagents();
        out.harness_name = harnessName;
        if (harnessVersion2 !== void 0) out.harness_version = harnessVersion2;
        return out;
      }
    };
  }
});

// src/session.ts
function rec(v) {
  return typeof v === "object" && v !== null && !Array.isArray(v) ? v : {};
}
function short(v) {
  if (typeof v !== "string") return void 0;
  const n = Buffer.byteLength(v, "utf8");
  return n >= 1 && n <= MAX_STR_BYTES ? v : void 0;
}
function str(v) {
  return typeof v === "string" && v !== "" ? v : void 0;
}
function createSession(deps, endpoints, otlp, binding, mode, ra) {
  return {
    deps,
    env: deps.env,
    endpoints,
    otlp,
    binding,
    mode,
    ra,
    depth: mode.kind === "subagent" ? mode.depth : 0,
    harnessVersion: short(deps.harnessVersion),
    now: deps.now,
    rollup: new RollUp(),
    toolSpans: /* @__PURE__ */ new Map(),
    persona: mode.kind === "subagent" ? mode.binding.persona : short(deps.env.TEVEL_AGENT_PERSONA) ?? "worker",
    started: false,
    stopped: false,
    sessionStart: 0,
    tracker: new PositionTracker(),
    last: { ident: {}, spanAttrs: {}, metricAttrs: {} }
  };
}
function agentName(s) {
  return s.persona ?? "subagent";
}
function positionOf(step2) {
  const p = { workflow: step2.workflow, step: step2.step, round: step2.round };
  if (step2.arm !== null) p.arm = step2.arm;
  return p;
}
function bindingPosition(b) {
  if (b.workflow === void 0 || b.step === void 0 || b.round === void 0) return void 0;
  const p = { workflow: b.workflow, step: b.step, round: b.round };
  if (b.arm !== void 0) p.arm = b.arm;
  return p;
}
function identity(s) {
  const ra = s.ra;
  if (s.mode.kind === "scheduler") {
    return { bead: ra[BEAD_ID], run: ra[RUN_ID], domain: ra[DOMAIN], epic: ra[EPIC_ID], epicRoot: ra[EPIC_ROOT] };
  }
  if (s.mode.kind === "subagent") {
    const b = s.mode.binding;
    return { bead: b.bead ?? ra[BEAD_ID], run: b.run ?? ra[RUN_ID], domain: b.domain, epic: b.epic, epicRoot: b.epic_root };
  }
  if (s.manual === void 0) return {};
  const ci = s.manual.currentIdentity();
  return { bead: ci.bead, domain: ci.domain, epic: ci.epic, epicRoot: ci.epicRoot };
}
function addPositionAttrs(spanAttrs, metricAttrs, position) {
  spanAttrs[WORKFLOW] = position.workflow;
  spanAttrs[WORKFLOW_STEP] = position.step;
  spanAttrs[STEP_ROUND] = position.round;
  if (position.arm) spanAttrs[STEP_ARM] = position.arm;
  metricAttrs[WORKFLOW] = position.workflow;
  metricAttrs[WORKFLOW_STEP] = position.step;
  metricAttrs[STEP_ROUND] = position.round;
}
function addIdentityAttrs(s, spanAttrs, metricAttrs, ident) {
  const b = str(ident.bead);
  const r = s.mode.kind === "manual" ? void 0 : str(ident.run);
  if (b !== void 0) spanAttrs[BEAD_ID] = b;
  if (r !== void 0) spanAttrs[RUN_ID] = r;
  for (const [key, val] of [
    [DOMAIN, ident.domain],
    [EPIC_ID, ident.epic],
    [EPIC_ROOT, ident.epicRoot]
  ]) {
    const v = str(val);
    if (v === void 0) continue;
    spanAttrs[key] = v;
    metricAttrs[key] = v;
  }
}
function build(s, position, parentCtx, ident) {
  const spanAttrs = {};
  const metricAttrs = {};
  if (position !== void 0) addPositionAttrs(spanAttrs, metricAttrs, position);
  addIdentityAttrs(s, spanAttrs, metricAttrs, ident);
  spanAttrs[HARNESS_NAME_KEY] = HARNESS_NAME;
  metricAttrs[HARNESS_NAME_KEY] = HARNESS_NAME;
  if (s.harnessVersion !== void 0) {
    spanAttrs[HARNESS_VERSION] = s.harnessVersion;
    metricAttrs[HARNESS_VERSION] = s.harnessVersion;
  }
  if (s.shacharVer !== void 0) metricAttrs[SHACHAR_VERSION] = s.shacharVer;
  return { position, parentCtx, ident, spanAttrs, metricAttrs };
}
function schedulerLocation(s, tp) {
  if (s.journal !== void 0) {
    const r = s.journal.poll(s.now());
    if (r.reset) s.tracker = new PositionTracker();
    for (const rep of r.reports) s.tracker.apply(rep);
  }
  const cur = s.tracker.current();
  const position = cur === void 0 ? void 0 : positionOf(cur);
  if (tp === void 0) return { position };
  const spanId = cur !== void 0 && cur.mol !== null ? deriveSpanId(tp.traceId, identityStep(cur.seq)) : tp.spanId;
  return { position, parentCtx: remoteParentContext(tp.traceId, spanId) };
}
async function manualLocation(s) {
  if (s.manual === void 0 || s.reader === void 0) return {};
  await s.manual.apply(s.reader.read(s.now()));
  return { position: s.manual.currentIdentity().position, parentCtx: s.manual.currentContext() };
}
function subagentLocation(s, b) {
  return {
    position: bindingPosition(b),
    parentCtx: s.invokeSpan === void 0 ? void 0 : spanContextOf(s.invokeSpan)
  };
}
async function refresh(s) {
  let loc;
  if (s.mode.kind === "scheduler") loc = schedulerLocation(s, s.mode.parent);
  else if (s.mode.kind === "manual") loc = await manualLocation(s);
  else loc = subagentLocation(s, s.mode.binding);
  s.last = build(s, loc.position, loc.parentCtx, identity(s));
  return s.last;
}
async function safeRefresh(s) {
  try {
    return await refresh(s);
  } catch {
    return s.last;
  }
}
function spawnIdentity(s, ident) {
  const id = { depth: s.depth, persona: agentName(s) };
  if (str(ident.bead)) id.bead = ident.bead;
  if (s.mode.kind !== "manual" && str(ident.run)) id.run = ident.run;
  if (str(ident.domain)) id.domain = ident.domain;
  if (str(ident.epic)) id.epic = ident.epic;
  if (str(ident.epicRoot)) id.epicRoot = ident.epicRoot;
  if (s.shacharVer !== void 0) id.shacharVersion = s.shacharVer;
  return id;
}
var init_session = __esm({
  "src/session.ts"() {
    "use strict";
    init_attrs();
    init_contract();
    init_otel();
    init_tracker();
    init_usage();
  }
});

// src/chat-hooks.ts
function beforeAgentStart(s, ev) {
  if (s.mode.kind !== "subagent" || s.persona !== void 0) return;
  const sp = rec(ev).systemPrompt;
  if (typeof sp !== "string") return;
  const m = ACTIVE_AGENT.exec(sp);
  if (m !== null) s.persona = m[1];
}
function messageStart(s, ev) {
  if (rec(rec(ev).message).role === "assistant") s.chatStart = s.now();
}
function contextEffort(ctx) {
  try {
    return short(ctx?.thinkingLevel);
  } catch {
    return void 0;
  }
}
function chatOf(msg, ctx) {
  const rawUsage = rec(msg.usage);
  const usage = normalizeUsage(rawUsage);
  const ctxEffort = contextEffort(ctx);
  const requestModel = short(msg.model);
  return {
    usage,
    withReasoning: usage.reasoning > 0 || typeof rawUsage.reasoning === "number",
    provider: short(msg.provider),
    requestModel,
    responseModel: short(msg.responseModel) ?? requestModel,
    effort: short(msg.thinkingLevel) ?? ctxEffort
  };
}
function chatStartTime(s, ts) {
  if (s.chatStart !== void 0) return s.chatStart;
  return typeof ts === "number" && Number.isFinite(ts) ? ts : s.now();
}
function chatSpanAttrs(c, snap) {
  const attrs = {
    [GENAI_OPERATION]: "chat",
    [GENAI_USAGE_INPUT]: c.usage.input,
    [GENAI_USAGE_OUTPUT]: c.usage.output,
    [GENAI_USAGE_CACHE_READ]: c.usage.cacheRead,
    [GENAI_USAGE_CACHE_CREATION]: c.usage.cacheWrite,
    ...snap.spanAttrs
  };
  if (c.provider !== void 0) attrs[GENAI_PROVIDER] = c.provider;
  if (c.requestModel !== void 0) attrs[GENAI_REQUEST_MODEL] = c.requestModel;
  if (c.responseModel !== void 0) attrs[GENAI_RESPONSE_MODEL] = c.responseModel;
  if (c.withReasoning) attrs[USAGE_REASONING] = c.usage.reasoning;
  if (c.effort !== void 0) attrs[REQUEST_EFFORT] = c.effort;
  return attrs;
}
function recordChatSpan(tracer, c, snap, times, failed) {
  const span = tracer.startSpan(
    c.requestModel !== void 0 ? `chat ${c.requestModel}` : "chat",
    { startTime: times.start, attributes: chatSpanAttrs(c, snap) },
    snap.parentCtx
  );
  if (failed) span.setStatus({ code: SpanStatusCode.ERROR });
  span.end(times.end);
}
function recordChatMetrics(ins, agent, c, snap, seconds) {
  const common = { [GENAI_AGENT]: agent };
  if (c.requestModel !== void 0) common[GENAI_REQUEST_MODEL] = c.requestModel;
  if (c.provider !== void 0) common[GENAI_PROVIDER] = c.provider;
  if (c.effort !== void 0) common[REQUEST_EFFORT] = c.effort;
  const types = [
    ["input", c.usage.input],
    ["output", c.usage.output],
    ["cache_read", c.usage.cacheRead],
    ["cache_write", c.usage.cacheWrite]
  ];
  if (c.withReasoning) types.push(["reasoning", c.usage.reasoning]);
  for (const [type, n] of types) {
    ins.tokenUsage.record(n, { [GENAI_TOKEN_TYPE]: type, ...common, ...snap.metricAttrs });
  }
  ins.operationDuration.record(seconds, { ...common, ...snap.metricAttrs });
}
async function messageEnd(s, ev, ctx) {
  const msg = rec(rec(ev).message);
  if (msg.role !== "assistant" || msg.usage === void 0 || msg.usage === null) return;
  const providers = s.providers;
  const instruments = s.instruments;
  if (providers === void 0 || instruments === void 0) return;
  const snap = await safeRefresh(s);
  const c = chatOf(msg, ctx);
  s.rollup.addChat(c.usage, { provider: c.provider, requestModel: c.requestModel, responseModel: c.responseModel, effort: c.effort });
  const start = chatStartTime(s, msg.timestamp);
  s.chatStart = void 0;
  const end = s.now();
  s.lastStopReason = typeof msg.stopReason === "string" ? msg.stopReason : void 0;
  if (snap.parentCtx !== void 0) recordChatSpan(providers.tracer, c, snap, { start, end }, msg.stopReason === "error");
  recordChatMetrics(instruments, agentName(s), c, snap, Math.max(0, end - start) / 1e3);
}
var ACTIVE_AGENT;
var init_chat_hooks = __esm({
  "src/chat-hooks.ts"() {
    "use strict";
    init_esm();
    init_attrs();
    init_session();
    init_usage();
    ACTIVE_AGENT = new RegExp(`<active_agent name="([A-Za-z0-9._-]{1,${MAX_STR_BYTES}})"/>`);
  }
});

// src/env.ts
function isSet(v) {
  return v !== void 0 && v !== "";
}
function validEndpoint(value) {
  if (value !== value.trim()) return false;
  let u;
  try {
    u = new URL(value);
  } catch {
    return false;
  }
  if (u.protocol !== "http:" && u.protocol !== "https:") return false;
  return u.hostname !== "";
}
function sdkDisabled(env) {
  return (env.OTEL_SDK_DISABLED ?? "").trim().toLowerCase() === "true";
}
function endpointState(env) {
  const off = { traces: false, metrics: false, logs: false };
  if (sdkDisabled(env)) {
    return { enabled: false, signals: off };
  }
  const invalid = ENDPOINT_VARS.find((name) => {
    const v = env[name];
    return isSet(v) && !validEndpoint(v);
  });
  if (invalid !== void 0) {
    return { enabled: false, signals: off, invalidVariable: invalid };
  }
  const general = isSet(env.OTEL_EXPORTER_OTLP_ENDPOINT);
  const signals = {
    traces: general || isSet(env.OTEL_EXPORTER_OTLP_TRACES_ENDPOINT),
    metrics: general || isSet(env.OTEL_EXPORTER_OTLP_METRICS_ENDPOINT),
    logs: general || isSet(env.OTEL_EXPORTER_OTLP_LOGS_ENDPOINT)
  };
  return { enabled: signals.traces || signals.metrics || signals.logs, signals };
}
function parseResourceAttributes(raw) {
  const out = {};
  if (!raw) return out;
  for (const part of raw.split(",")) {
    const eq = part.indexOf("=");
    if (eq < 0) continue;
    const key = part.slice(0, eq).trim();
    if (key === "") continue;
    try {
      out[key] = decodeURIComponent(part.slice(eq + 1).trim());
    } catch {
      continue;
    }
  }
  return out;
}
function byteLen(s) {
  return Buffer.byteLength(s, "utf8");
}
function boundedString(v, max) {
  if (typeof v !== "string") return void 0;
  const n = byteLen(v);
  return n >= 1 && n <= max ? v : void 0;
}
function isPlainObject2(v) {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}
function intIn(v, min, max) {
  return typeof v === "number" && Number.isInteger(v) && v >= min && v <= max ? v : void 0;
}
function nameToken(v) {
  return typeof v === "string" && NAME_GRAMMAR.test(v) ? v : void 0;
}
function safeTokenOrUndefined(v) {
  return safeToken(v) ?? void 0;
}
function absoluteSinkPath(v) {
  if (typeof v !== "string" || !v.startsWith("/")) return void 0;
  return byteLen(v) <= MAX_SINK_PATH_BYTES && !v.includes("\0") ? v : void 0;
}
function namespacedBinding(raw) {
  if (!raw) return void 0;
  let parsed;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return void 0;
  }
  if (!isPlainObject2(parsed)) return void 0;
  const v = parsed[BINDING_NAMESPACE];
  return isPlainObject2(v) ? v : void 0;
}
function readBinding(env) {
  const v = namespacedBinding(env.PI_SUBAGENT_EXTENSION_BINDINGS);
  if (v === void 0) return void 0;
  const b = {};
  for (const [k, validate] of Object.entries(BINDING_FIELDS)) {
    const val = validate(v[k]);
    if (val !== void 0) b[k] = val;
  }
  return b;
}
function buildBinding(b) {
  const out = {};
  for (const [k, val] of Object.entries(b)) {
    if (typeof val === "string" || typeof val === "number") out[k] = val;
  }
  return out;
}
function resolveMode(env, binding) {
  if (binding) return { kind: "subagent", depth: binding.depth ?? 1, binding };
  const parent = parseTraceparent(env.TRACEPARENT);
  if (parent) return { kind: "scheduler", parent };
  if (isSet(env.TEVEL_SCHEDULER_RUN)) return { kind: "scheduler" };
  return { kind: "manual" };
}
function stuckSeconds(env) {
  const raw = env.TEVEL_TELEMETRY_TOOL_STUCK_SECONDS?.trim();
  if (raw === void 0 || !/^\d+$/.test(raw)) return 600;
  const n = Number.parseInt(raw, 10);
  if (!Number.isSafeInteger(n)) return 600;
  return n < 60 ? 60 : n;
}
var ENDPOINT_VARS, NAME_GRAMMAR, MAX_SINK_PATH_BYTES, MAX_DEPTH, BINDING_FIELDS;
var init_env = __esm({
  "src/env.ts"() {
    "use strict";
    init_attrs();
    init_contract();
    ENDPOINT_VARS = [
      "OTEL_EXPORTER_OTLP_ENDPOINT",
      "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
      "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
      "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"
    ];
    NAME_GRAMMAR = /^[a-z][a-z0-9-]*$/;
    MAX_SINK_PATH_BYTES = 4096;
    MAX_DEPTH = 64;
    BINDING_FIELDS = {
      traceparent: (v) => typeof v === "string" && parseTraceparent(v) !== null ? v : void 0,
      depth: (v) => intIn(v, 1, MAX_DEPTH),
      persona: (v) => boundedString(v, MAX_STR_BYTES),
      usage_sink: absoluteSinkPath,
      workflow: nameToken,
      step: nameToken,
      round: (v) => intIn(v, 1, Number.POSITIVE_INFINITY),
      arm: safeTokenOrUndefined,
      bead: safeTokenOrUndefined,
      run: safeTokenOrUndefined,
      domain: safeTokenOrUndefined,
      epic: safeTokenOrUndefined,
      epic_root: safeTokenOrUndefined,
      shachar_version: (v) => boundedString(v, MAX_STR_BYTES)
    };
  }
});

// src/lookups.ts
import { execFile } from "node:child_process";
import { accessSync, constants as constants2, statSync as statSync2 } from "node:fs";
import { join as join2 } from "node:path";
function findOnPath(name, env) {
  for (const dir of (env.PATH ?? "").split(":")) {
    if (dir === "") continue;
    const candidate = join2(dir, name);
    try {
      if (!statSync2(candidate).isFile()) continue;
      accessSync(candidate, constants2.X_OK);
      return candidate;
    } catch {
      continue;
    }
  }
  return void 0;
}
async function shacharVersion(env, run = defaultRunner) {
  const path3 = findOnPath("shachar", env);
  if (path3 === void 0) return void 0;
  const r = await run(path3, ["--version"], { timeoutMs: 2e3 });
  if (r.code !== 0) return void 0;
  const first = (r.stdout.split("\n")[0] ?? "").trim();
  const n = Buffer.byteLength(first, "utf8");
  return n >= 1 && n <= MAX_STR_BYTES ? first : void 0;
}
async function fetchBead(bd, id, run, timeoutMs) {
  const r = await run(bd, ["show", id, "--json"], { timeoutMs });
  if (r.code !== 0) return null;
  let parsed;
  try {
    parsed = JSON.parse(r.stdout);
  } catch {
    return null;
  }
  const obj = Array.isArray(parsed) ? parsed[0] : parsed;
  return typeof obj === "object" && obj !== null && !Array.isArray(obj) ? obj : null;
}
function collectEpic(rec2, isStart, epics) {
  if (isStart || rec2.issue_type !== "epic") return true;
  const eid = safeToken(rec2.id);
  if (eid === null) return false;
  epics.push(eid);
  return true;
}
function nextBeadId(parent, visited) {
  if (parent === void 0 || parent === null || parent === "") return "";
  const nid = safeToken(parent);
  return nid === null || visited.has(nid) ? null : nid;
}
function epicChain(epics) {
  return epics.length === 0 ? {} : { epic: epics[0], epicRoot: epics[epics.length - 1] };
}
async function walkEpicChain(bd, bead, run, now) {
  const deadline = now() + 5e3;
  const visited = /* @__PURE__ */ new Set([bead]);
  const epics = [];
  let id = bead;
  for (let calls = 0; calls < 16; calls++) {
    const remaining = deadline - now();
    if (remaining <= 0) return {};
    const rec2 = await fetchBead(bd, id, run, remaining);
    if (rec2 === null || !collectEpic(rec2, id === bead, epics)) return {};
    const nid = nextBeadId(rec2.parent, visited);
    if (nid === "") return epicChain(epics);
    if (nid === null) return {};
    visited.add(nid);
    id = nid;
  }
  return {};
}
async function resolveEpics(bead, env, run = defaultRunner, now = Date.now) {
  if (safeToken(bead) === null) return {};
  const bd = findOnPath("bd", env);
  if (bd === void 0) return {};
  return walkEpicChain(bd, bead, run, now);
}
var defaultRunner;
var init_lookups = __esm({
  "src/lookups.ts"() {
    "use strict";
    init_attrs();
    init_contract();
    defaultRunner = (file, args, opts) => new Promise((resolve3) => {
      try {
        execFile(
          file,
          args,
          {
            timeout: opts.timeoutMs,
            killSignal: "SIGKILL",
            maxBuffer: 1 << 20,
            encoding: "utf8",
            shell: false,
            windowsHide: true
          },
          (err, stdout) => {
            if (!err) return resolve3({ code: 0, stdout });
            const code = err.code;
            const killed = err.killed === true;
            if (!killed && typeof code === "number") return resolve3({ code, stdout: String(stdout ?? "") });
            resolve3({ code: null, stdout: "" });
          }
        );
      } catch {
        resolve3({ code: null, stdout: "" });
      }
    });
  }
});

// src/userdir.ts
import { chmodSync, lstatSync as lstatSync2, mkdirSync } from "node:fs";
import { join as join3 } from "node:path";
function userTempDir(root, uid) {
  return join3(root, `tevel-telemetry-${uid ?? "user"}`);
}
function ensurePrivateDir(dir, uid) {
  mkdirSync(dir, { recursive: true, mode: 448 });
  const st = lstatSync2(dir);
  if (st.isSymbolicLink() || !st.isDirectory()) {
    throw new Error("telemetry directory is not a real directory");
  }
  if (uid !== void 0 && st.uid !== uid) {
    throw new Error("telemetry directory is not owned by the current user");
  }
  if ((st.mode & 63) !== 0) chmodSync(dir, 448);
}
var init_userdir = __esm({
  "src/userdir.ts"() {
    "use strict";
  }
});

// src/sources.ts
import { randomBytes } from "node:crypto";
import { closeSync as closeSync2, openSync as openSync2, readSync as readSync2, statSync as statSync3, unlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { join as join4 } from "node:path";
function readRange(path3, start, length) {
  let fd = null;
  try {
    fd = openSync2(path3, "r");
    const buf = Buffer.alloc(length);
    let got = 0;
    while (got < length) {
      const n = readSync2(fd, buf, got, length - got, start + got);
      if (n <= 0) break;
      got += n;
    }
    return buf.subarray(0, got);
  } catch {
    return null;
  } finally {
    if (fd !== null) {
      try {
        closeSync2(fd);
      } catch {
      }
    }
  }
}
function asRecord(v) {
  return typeof v === "object" && v !== null ? v : null;
}
function parseJsonObject(line) {
  if (line.trim() === "") return null;
  try {
    return asRecord(JSON.parse(line));
  } catch {
    return null;
  }
}
function phaseReport(e, now) {
  const data = asRecord(e.data);
  if (data === null || !Number.isInteger(e.seq) || typeof data.phase !== "string") return null;
  const parsed = typeof e.ts === "string" ? Date.parse(e.ts) : NaN;
  return {
    seq: e.seq,
    time: Number.isFinite(parsed) ? parsed : now,
    phase: data.phase,
    detail: typeof data.detail === "string" ? data.detail : ""
  };
}
function parseJournalLine(line, now) {
  const e = parseJsonObject(line);
  if (e === null) return null;
  if (e.event === "worker.started") return "reset";
  return e.event === "worker.phase" ? phaseReport(e, now) : null;
}
function createPositionFile(dirRoot = tmpdir(), uid = process.getuid?.()) {
  const dir = userTempDir(dirRoot, uid);
  ensurePrivateDir(dir, uid);
  const file = join4(dir, `position-${process.pid}-${randomBytes(6).toString("hex")}`);
  closeSync2(openSync2(file, "wx", 384));
  return file;
}
function parseLines(buf, pos, now, out) {
  let at = pos;
  for (let nl = buf.indexOf(NL, at); nl >= 0; nl = buf.indexOf(NL, at)) {
    const parsed = nl - at <= POSITION_MAX_LINE ? parsePositionLine(buf.subarray(at, nl).toString("utf8")) : null;
    if (parsed !== null) out.push({ phase: parsed.phase, detail: parsed.detail, time: now });
    at = nl + 1;
  }
  return at;
}
function removePositionFile(path3) {
  try {
    unlinkSync(path3);
  } catch {
  }
}
var JOURNAL_CHUNK, JOURNAL_MAX_POLL_BYTES, JOURNAL_MAX_LINE, POSITION_MAX_READ, POSITION_MAX_LINE, NL, JournalTail, PositionFileReader;
var init_sources = __esm({
  "src/sources.ts"() {
    "use strict";
    init_contract();
    init_userdir();
    JOURNAL_CHUNK = 1024 * 1024;
    JOURNAL_MAX_POLL_BYTES = 4 * JOURNAL_CHUNK;
    JOURNAL_MAX_LINE = 65536;
    POSITION_MAX_READ = 65536;
    POSITION_MAX_LINE = 512;
    NL = 10;
    JournalTail = class {
      path;
      offset = 0;
      cachedSize = -1;
      cachedMtime = -1;
      /** The unterminated tail of the last chunk, never more than JOURNAL_MAX_LINE bytes. */
      pending = Buffer.alloc(0);
      /** True while dropping an over-long line up to its newline. */
      skipping = false;
      constructor(path3) {
        this.path = path3;
      }
      /**
       * The resets and phase reports appended since the last poll. One poll reads at most
       * JOURNAL_MAX_POLL_BYTES, so its report list is bounded too; a longer backlog (a first poll of a
       * long journal) is read on by the following polls, in order — the tracker needs every report
       * since the last `worker.started`, so the backlog is delayed, never dropped.
       */
      poll(now = Date.now()) {
        const result = { reset: false, reports: [] };
        try {
          let st;
          try {
            st = statSync3(this.path);
          } catch {
            return result;
          }
          if (st.size === this.cachedSize && st.mtimeMs === this.cachedMtime) return result;
          if (st.size < this.offset) this.restart(result);
          this.readBudget(st.size, now, result);
          if (this.offset >= st.size) {
            this.cachedSize = st.size;
            this.cachedMtime = st.mtimeMs;
          }
        } catch {
        }
        return result;
      }
      restart(result) {
        result.reset = true;
        this.offset = 0;
        this.pending = Buffer.alloc(0);
        this.skipping = false;
      }
      readBudget(size, now, result) {
        const stop = Math.min(size, this.offset + JOURNAL_MAX_POLL_BYTES);
        while (this.offset < stop) {
          const chunk = readRange(this.path, this.offset, Math.min(JOURNAL_CHUNK, stop - this.offset));
          if (chunk === null || chunk.length === 0) break;
          this.offset += chunk.length;
          this.consume(chunk, now, result);
        }
      }
      consume(chunk, now, result) {
        let data = chunk;
        if (this.skipping) {
          const nl2 = data.indexOf(NL);
          if (nl2 < 0) return;
          this.skipping = false;
          data = data.subarray(nl2 + 1);
        }
        if (this.pending.length > 0) data = Buffer.concat([this.pending, data]);
        let nl = data.indexOf(NL);
        while (nl >= 0) {
          if (nl <= JOURNAL_MAX_LINE) this.handleLine(data.subarray(0, nl).toString("utf8"), now, result);
          data = data.subarray(nl + 1);
          nl = data.indexOf(NL);
        }
        this.skipping = data.length > JOURNAL_MAX_LINE;
        this.pending = this.skipping ? Buffer.alloc(0) : Buffer.from(data);
      }
      handleLine(line, now, result) {
        const parsed = parseJournalLine(line, now);
        if (parsed === "reset") {
          result.reset = true;
          result.reports = [];
        } else if (parsed !== null) {
          result.reports.push(parsed);
        }
      }
    };
    PositionFileReader = class {
      path;
      offset = 0;
      skipping = false;
      constructor(path3) {
        this.path = path3;
      }
      read(now = Date.now()) {
        const out = [];
        try {
          const buf = readRange(this.path, this.offset, POSITION_MAX_READ);
          if (buf === null || buf.length === 0) return out;
          const start = this.skipOverlong(buf);
          if (start < 0) return out;
          let pos = parseLines(buf, start, now, out);
          if (buf.length - pos > POSITION_MAX_LINE) {
            this.skipping = true;
            pos = buf.length;
          }
          this.offset += pos;
        } catch {
        }
        return out;
      }
      // While skipping an over-long line: the offset just past its newline, or -1 (offset advanced
      // past the whole buffer) when the newline is not in this read. 0 when not skipping.
      skipOverlong(buf) {
        if (!this.skipping) return 0;
        const nl = buf.indexOf(NL);
        if (nl < 0) {
          this.offset += buf.length;
          return -1;
        }
        this.skipping = false;
        return nl + 1;
      }
    };
  }
});

// src/tool-hooks.ts
function isAborted(ev, ctx) {
  if (ev.isError !== true) return false;
  try {
    if (ctx?.signal?.aborted === true) return true;
  } catch {
  }
  const content = rec(ev.result).content;
  if (!Array.isArray(content)) return false;
  const first = rec(content[0]);
  return first.type === "text" && first.text === "Operation aborted";
}
function toolOutcome(e, ctx) {
  if (e.isError !== true) return "ok";
  return isAborted(e, ctx) ? "interrupted" : "error";
}
function onLongRunning(s, call, elapsedSeconds) {
  if (s.providers === void 0) return;
  const snap = call.data.snap;
  const attributes = {
    [GENAI_TOOL_NAME]: call.tool,
    [GENAI_TOOL_CALL_ID]: call.id,
    [TOOL_ELAPSED_SECONDS]: elapsedSeconds
  };
  for (const k of LONG_RUNNING_ATTRS) {
    const v = snap.spanAttrs[k];
    if (v !== void 0) attributes[k] = v;
  }
  s.providers.logger.emit({
    timestamp: s.now(),
    severityNumber: SeverityNumber.WARN,
    severityText: "WARN",
    eventName: LOG_TOOL_LONG_RUNNING,
    body: LOG_TOOL_LONG_RUNNING,
    attributes,
    context: call.data.span !== void 0 ? spanContextOf(call.data.span) : void 0
  });
}
function endTool(s, call, outcome, endTime) {
  const span = call.data.span;
  if (span !== void 0) {
    span.setAttribute(TOOL_OUTCOME, outcome);
    if (call.longRunning) span.setAttribute(TOOL_LONG_RUNNING, true);
    if (outcome === "incomplete") span.setAttribute(SPAN_INCOMPLETE, true);
    if (outcome === "error") span.setStatus({ code: SpanStatusCode.ERROR });
    span.end(endTime);
    s.toolSpans.delete(call.id);
  }
  if (s.instruments === void 0) return;
  const m = call.data.snap.metricAttrs;
  s.instruments.toolCalls.add(1, {
    [GENAI_AGENT]: call.agent,
    [GENAI_TOOL_NAME]: call.tool,
    [OUTCOME]: outcome,
    ...m
  });
  s.instruments.toolDuration.record(Math.max(0, endTime - call.start) / 1e3, {
    [GENAI_AGENT]: call.agent,
    [GENAI_TOOL_NAME]: call.tool,
    ...m
  });
}
function argumentsBytes(args) {
  try {
    return Buffer.byteLength(JSON.stringify(args ?? null) ?? "null", "utf8");
  } catch {
    return void 0;
  }
}
function toolParent(s, parentId, snap) {
  const nested = typeof parentId === "string" ? s.toolSpans.get(parentId) : void 0;
  return nested !== void 0 ? spanContextOf(nested) : snap.parentCtx;
}
function startToolSpan(s, tracer, call, snap, parent) {
  const attrs = {
    [GENAI_OPERATION]: "execute_tool",
    [GENAI_TOOL_NAME]: call.tool,
    [GENAI_TOOL_CALL_ID]: call.id,
    ...snap.spanAttrs
  };
  if (call.argsBytes !== void 0) attrs[TOOL_ARGUMENTS_BYTES] = call.argsBytes;
  const span = tracer.startSpan(`execute_tool ${call.tool}`, { startTime: s.now(), attributes: attrs }, parent);
  s.toolSpans.set(call.id, span);
  return span;
}
async function toolStart(s, ev) {
  const providers = s.providers;
  const watchdog = s.watchdog;
  if (providers === void 0 || watchdog === void 0) return;
  const e = rec(ev);
  const id = typeof e.toolCallId === "string" ? e.toolCallId : void 0;
  const tool = typeof e.toolName === "string" ? e.toolName : "unknown";
  if (id === void 0) return;
  const snap = await safeRefresh(s);
  const argsBytes = argumentsBytes(e.args);
  const parent = toolParent(s, e.parentToolCallId, snap);
  const span = parent === void 0 ? void 0 : startToolSpan(s, providers.tracer, { id, tool, argsBytes }, snap, parent);
  watchdog.begin(id, agentName(s), tool, { span, snap });
}
function plainObject(v) {
  return typeof v === "object" && v !== null && !Array.isArray(v) ? v : void 0;
}
function toolCall(s, ev) {
  if (s.bridge === void 0 || s.watchdog === void 0) return;
  const e = rec(ev);
  if (typeof e.toolName !== "string" || typeof e.toolCallId !== "string") return;
  const input = plainObject(e.input);
  if (input === void 0) return;
  const call = s.watchdog.inFlight().find((c) => c.id === e.toolCallId);
  const snap = call?.data.snap ?? s.last;
  s.bridge.onToolCall(
    { toolName: e.toolName, toolCallId: e.toolCallId, input },
    {
      toolSpan: call?.data.span,
      position: snap.position,
      identity: spawnIdentity(s, snap.ident),
      spanAttrs: snap.spanAttrs,
      metricAttrs: snap.metricAttrs
    }
  );
}
async function toolEnd(s, ev, ctx) {
  if (s.watchdog === void 0) return;
  const e = rec(ev);
  if (typeof e.toolCallId !== "string") return;
  const call = s.watchdog.end(e.toolCallId);
  if (call !== void 0) endTool(s, call, toolOutcome(e, ctx), s.now());
  s.rollup.addToolCall();
  s.bridge?.onToolEnd({
    toolName: typeof e.toolName === "string" ? e.toolName : "",
    toolCallId: e.toolCallId,
    result: e.result,
    isError: e.isError === true
  });
  await safeRefresh(s);
}
var LONG_RUNNING_ATTRS;
var init_tool_hooks = __esm({
  "src/tool-hooks.ts"() {
    "use strict";
    init_esm();
    init_esm7();
    init_attrs();
    init_otel();
    init_session();
    LONG_RUNNING_ATTRS = [WORKFLOW, WORKFLOW_STEP, STEP_ROUND, STEP_ARM, BEAD_ID, EPIC_ID, EPIC_ROOT];
  }
});

// src/usage-io.ts
import { closeSync as closeSync3, constants as constants3, existsSync, mkdirSync as mkdirSync2, openSync as openSync3, readFileSync as readFileSync2, readSync as readSync3, renameSync, statSync as statSync4, unlinkSync as unlinkSync2, writeFileSync, writeSync } from "node:fs";
import { basename as basename2, dirname as dirname2, join as join5 } from "node:path";
import { randomBytes as randomBytes2 } from "node:crypto";
function readAll(fd, length, position) {
  const buf = Buffer.alloc(length);
  let got = 0;
  while (got < length) {
    const r = readSync3(fd, buf, got, length - got, position + got);
    if (r <= 0) break;
    got += r;
  }
  return buf.subarray(0, got);
}
function readFrom(path3, offset) {
  try {
    const fd = openSync3(path3, "r");
    try {
      const size = statSync4(path3).size;
      return size <= offset ? Buffer.alloc(0) : readAll(fd, Math.min(size - offset, MAX_SINK_READ_BYTES), offset);
    } finally {
      closeSync3(fd);
    }
  } catch {
    return null;
  }
}
function readSinkSince(path3, offset, skipping = false) {
  const lines = [];
  const buf = readFrom(path3, offset);
  if (buf === null || buf.length === 0) return { lines, offset, skipping };
  let pos = 0;
  if (skipping) {
    const nl = buf.indexOf(NL2);
    if (nl < 0) return { lines, offset: offset + buf.length, skipping: true };
    pos = nl + 1;
  }
  for (let nl = buf.indexOf(NL2, pos); nl >= 0; nl = buf.indexOf(NL2, pos)) {
    const parsed = nl - pos <= MAX_SINK_LINE_BYTES ? parseSinkLine(buf.toString("utf8", pos, nl)) : null;
    if (parsed) lines.push(parsed);
    pos = nl + 1;
  }
  if (buf.length - pos > MAX_SINK_LINE_BYTES) return { lines, offset: offset + buf.length, skipping: true };
  return { lines, offset: offset + pos, skipping: false };
}
function appendSinkLine(path3, line) {
  try {
    const fd = openSync3(path3, SINK_APPEND_FLAGS, 384);
    try {
      writeSync(fd, JSON.stringify(line) + "\n");
    } finally {
      closeSync3(fd);
    }
  } catch {
  }
}
function sinkDir(stateDir, tmpdir2, uid) {
  try {
    const base = sinkDirPath(stateDir, tmpdir2, uid);
    if (stateDir) {
      mkdirSync2(base, { recursive: true, mode: 448 });
      return base;
    }
    ensurePrivateDir(userTempDir(tmpdir2, uid), uid);
    ensurePrivateDir(base, uid);
    return base;
  } catch {
    return null;
  }
}
function sinkDirPath(stateDir, tmpdir2, uid) {
  return stateDir ? join5(stateDir, "telemetry", "usage") : join5(userTempDir(tmpdir2, uid), "usage");
}
function isOwnSinkPath(path3, stateDir, tmpdir2, uid) {
  return dirname2(path3) === sinkDirPath(stateDir, tmpdir2, uid) && SINK_NAME.test(basename2(path3));
}
function mergeUsageFiles(prev, obj) {
  const out = { ...prev, ...obj };
  for (const k of SUMMED_KEYS) {
    out[k] = nonNegInt(prev[k]) + nonNegInt(obj[k]);
  }
  const merged = /* @__PURE__ */ new Map();
  for (const e of [...parseSubagents(prev.subagents), ...parseSubagents(obj.subagents)]) {
    const k = subagentKey(e);
    const cur = merged.get(k);
    if (cur) cur.count += e.count;
    else merged.set(k, { ...e });
  }
  out.subagents = [...merged.values()];
  return out;
}
function mergedWithExisting(path3, obj) {
  try {
    if (!existsSync(path3) || statSync4(path3).size > MAX_USAGE_FILE_BYTES) return obj;
    const prev = JSON.parse(readFileSync2(path3, "utf8"));
    return isRecord(prev) ? mergeUsageFiles(prev, obj) : obj;
  } catch {
    return obj;
  }
}
function writeUsageFileAtomic(path3, obj) {
  const tmp = `${path3}.tmp-${process.pid}-${randomBytes2(4).toString("hex")}`;
  try {
    writeFileSync(tmp, JSON.stringify(mergedWithExisting(path3, obj)), { mode: 384 });
    renameSync(tmp, path3);
  } catch {
    try {
      unlinkSync2(tmp);
    } catch {
    }
  }
}
var MAX_SINK_LINE_BYTES, MAX_SINK_READ_BYTES, SINK_NAME, SINK_APPEND_FLAGS, MAX_USAGE_FILE_BYTES, NL2, SUMMED_KEYS;
var init_usage_io = __esm({
  "src/usage-io.ts"() {
    "use strict";
    init_usage();
    init_userdir();
    MAX_SINK_LINE_BYTES = 65536;
    MAX_SINK_READ_BYTES = 1024 * 1024;
    SINK_NAME = /^[0-9a-f]{16}\.jsonl$/;
    SINK_APPEND_FLAGS = constants3.O_WRONLY | constants3.O_APPEND | constants3.O_CREAT | constants3.O_NOFOLLOW;
    MAX_USAGE_FILE_BYTES = 64 * 1024;
    NL2 = 10;
    SUMMED_KEYS = [
      "input_tokens",
      "output_tokens",
      "cache_read_tokens",
      "cache_write_tokens",
      "reasoning_tokens",
      "total_input_tokens",
      "total_output_tokens",
      "chat_calls",
      "tool_calls",
      "subagent_calls"
    ];
  }
});

// src/shutdown.ts
async function step(fn) {
  try {
    await fn();
  } catch {
  }
}
function endInFlight(s) {
  const t = s.now();
  for (const call of s.watchdog?.inFlight() ?? []) {
    s.watchdog?.end(call.id);
    endTool(s, call, "incomplete", t);
  }
}
function invokeSpanAttrs(s, snap) {
  const r = s.rollup;
  const line = r.toSinkLine(agentName(s));
  const own = r.own();
  const attrs = {
    ...snap.spanAttrs,
    [GENAI_OPERATION]: "invoke_agent",
    [GENAI_AGENT]: agentName(s),
    [GENAI_USAGE_INPUT]: own.input,
    [GENAI_USAGE_OUTPUT]: own.output,
    [GENAI_USAGE_CACHE_READ]: own.cacheRead,
    [GENAI_USAGE_CACHE_CREATION]: own.cacheWrite,
    [USAGE_TOTAL_INPUT]: r.totalInput(),
    [USAGE_TOTAL_OUTPUT]: r.totalOutput(),
    [AGENT_DEPTH]: s.depth,
    [AGENT_TOOL_CALLS]: r.toolCalls,
    [AGENT_SUBAGENT_CALLS]: r.subagentCalls
  };
  if (line.request_model !== "") attrs[GENAI_REQUEST_MODEL] = line.request_model;
  if (line.response_model !== "") attrs[GENAI_RESPONSE_MODEL] = line.response_model;
  if (line.provider !== "") attrs[GENAI_PROVIDER] = line.provider;
  if (line.effort !== "") attrs[REQUEST_EFFORT] = line.effort;
  return attrs;
}
async function finishSubagent(s, b, snap) {
  await step(() => {
    const span = s.invokeSpan;
    if (span === void 0) return;
    const attrs = invokeSpanAttrs(s, snap);
    span.updateName(`invoke_agent ${agentName(s)}`);
    span.setAttributes(attrs);
    span.end(s.now());
  });
  await step(() => {
    if (b.usage_sink !== void 0) appendSinkLine(b.usage_sink, s.rollup.toSinkLine(agentName(s)));
  });
}
function invocationOutcome(stopReason) {
  if (stopReason === "error") return "error";
  return stopReason === "aborted" ? "interrupted" : "ok";
}
function recordInvocation(s, snap) {
  s.instruments?.invocations.add(1, {
    [GENAI_AGENT]: agentName(s),
    [AGENT_DEPTH]: s.depth,
    [OUTCOME]: invocationOutcome(s.lastStopReason),
    ...snap.metricAttrs
  });
}
function writeUsageFile(s) {
  const path3 = str(s.env.TEVEL_SCHEDULER_USAGE_FILE);
  if (path3 === void 0) return;
  writeUsageFileAtomic(path3, s.rollup.toUsageFile(agentName(s), HARNESS_NAME, s.harnessVersion));
}
function removeOwnPositionFile(s) {
  const path3 = s.positionPath;
  if (path3 === void 0) return;
  removePositionFile(path3);
  if (s.env.TEVEL_TELEMETRY_POSITION_FILE === path3) delete s.env.TEVEL_TELEMETRY_POSITION_FILE;
}
async function flush(s) {
  const p = s.providers;
  if (p === void 0) return;
  const budget = s.deps.flushBudgetMs;
  const t0 = performance.now();
  await step(() => p.forceFlush(budget));
  const remaining = Math.max(0, budget - (performance.now() - t0));
  await step(() => p.shutdown(remaining));
}
async function shutdown(s) {
  if (!s.started || s.stopped) return;
  s.stopped = true;
  await step(() => s.watchdog?.stop());
  await step(() => endInFlight(s));
  await step(() => s.bridge?.drainAll());
  const snap = await safeRefresh(s);
  await step(() => s.manual?.shutdown(s.now()));
  if (s.mode.kind === "subagent") await finishSubagent(s, s.mode.binding, snap);
  await step(() => recordInvocation(s, snap));
  if (s.depth === 0) await step(() => writeUsageFile(s));
  await step(() => removeOwnPositionFile(s));
  await step(() => s.bridge?.cleanup());
  await flush(s);
}
var init_shutdown = __esm({
  "src/shutdown.ts"() {
    "use strict";
    init_attrs();
    init_session();
    init_sources();
    init_tool_hooks();
    init_usage_io();
  }
});

// src/manual.ts
var ManualTraces;
var init_manual = __esm({
  "src/manual.ts"() {
    "use strict";
    init_esm();
    init_attrs();
    init_otel();
    init_tracker();
    ManualTraces = class {
      tracker = new PositionTracker();
      stepSpans = /* @__PURE__ */ new Map();
      workflowSpans = /* @__PURE__ */ new Map();
      epics = /* @__PURE__ */ new Map();
      deps;
      ordinal = 0;
      pending = /* @__PURE__ */ new Set();
      finalized = /* @__PURE__ */ new Set();
      roundsRecorded = false;
      queue = Promise.resolve();
      constructor(deps) {
        this.deps = deps;
      }
      // apply feeds report lines in order. Calls are serialized so concurrent callers cannot
      // interleave two lines; it never rejects.
      apply(lines) {
        const run = this.queue.then(async () => {
          for (const line of lines) {
            try {
              const events = this.tracker.apply({
                seq: ++this.ordinal,
                time: line.time,
                phase: line.phase,
                detail: line.detail
              });
              await this.handle(events, false);
              this.finalizePending(false);
            } catch {
            }
          }
        });
        this.queue = run;
        return run;
      }
      currentContext() {
        try {
          const cur = this.tracker.current();
          const span = cur === void 0 ? void 0 : this.stepSpans.get(cur.index);
          return span === void 0 ? void 0 : spanContextOf(span);
        } catch {
          return void 0;
        }
      }
      currentIdentity() {
        try {
          const cur = this.tracker.current();
          if (cur === void 0) return {};
          const out = {
            position: { workflow: cur.workflow, step: cur.step, round: cur.round }
          };
          if (cur.arm !== null) out.position.arm = cur.arm;
          const root = this.rootOfStep(cur);
          if (root.bead !== null) out.bead = root.bead;
          if (root.domain !== null) out.domain = root.domain;
          const e = this.epics.get(root.key);
          if (e?.epic !== void 0) out.epic = e.epic;
          if (e?.epicRoot !== void 0) out.epicRoot = e.epicRoot;
          return out;
        } catch {
          return {};
        }
      }
      // shutdown closes everything still open at `now`, then records the rounds points once.
      shutdown(now) {
        const run = this.queue.then(async () => {
          try {
            await this.handle(this.tracker.close(now), true);
          } catch {
          }
          try {
            this.finalizePending(true);
          } catch {
          }
          if (this.roundsRecorded) return;
          this.roundsRecorded = true;
          try {
            this.recordRounds();
          } catch {
          }
        });
        this.queue = run;
        return run;
      }
      async handle(events, closing) {
        for (const ev of events) {
          try {
            switch (ev.type) {
              case "workflowOpened":
                await this.onWorkflowOpened(this.tracker.workflows()[ev.workflow]);
                break;
              case "stepOpened":
                await this.onStepOpened(this.tracker.steps()[ev.step]);
                break;
              case "stepClosed":
                this.onStepClosed(this.tracker.steps()[ev.step]);
                break;
              case "workflowClosed":
                this.onWorkflowClosed(this.tracker.workflows()[ev.workflow], closing);
                break;
            }
          } catch {
          }
        }
      }
      async onWorkflowOpened(w) {
        const root = this.rootOfWorkflow(w);
        await this.resolveEpics(root);
        let parent;
        if (w.parent.kind === "step") {
          const s = this.stepSpans.get(w.parent.step);
          if (s !== void 0) parent = spanContextOf(s);
        } else if (w.parent.kind === "workflow") {
          const pw = this.tracker.workflowOf(w.parent.mol);
          const s = pw === void 0 ? void 0 : this.workflowSpans.get(pw.index);
          if (s !== void 0) parent = spanContextOf(s);
        }
        const attrs = {
          [WORKFLOW]: w.workflow,
          [WORKFLOW_MOLECULE]: w.mol,
          [WORKFLOW_ORIGIN]: "manual",
          ...this.traceIdentity(root)
        };
        if (w.parentStep !== null) attrs[WORKFLOW_PARENT_STEP] = w.parentStep;
        this.workflowSpans.set(w.index, this.start(`workflow ${w.workflow}`, w.start, attrs, parent));
      }
      async onStepOpened(s) {
        const root = this.rootOfStep(s);
        await this.resolveEpics(root);
        let parent;
        if (s.mol !== null) {
          const w = this.tracker.workflowOf(s.mol);
          const ws = w === void 0 ? void 0 : this.workflowSpans.get(w.index);
          if (ws !== void 0) parent = spanContextOf(ws);
        }
        const attrs = {
          [WORKFLOW]: s.workflow,
          [WORKFLOW_STEP]: s.step,
          [STEP_ROUND]: s.round,
          [WORKFLOW_ORIGIN]: "manual",
          ...this.traceIdentity(root)
        };
        if (s.bead !== null) attrs[STEP_BEAD] = s.bead;
        if (s.arm !== null) attrs[STEP_ARM] = s.arm;
        if (s.mol !== null) attrs[WORKFLOW_MOLECULE] = s.mol;
        this.stepSpans.set(s.index, this.start(`step ${s.workflow}.${s.step}`, s.start, attrs, parent));
      }
      onStepClosed(s) {
        const span = this.stepSpans.get(s.index);
        if (span === void 0) return;
        if (s.openAtEnd) span.setAttribute(SPAN_INCOMPLETE, true);
        span.end(s.end ?? s.start);
        const p = this.tracker.stepDurationPoint(s, "incomplete");
        this.deps.instruments.stepDuration.record(p.value, this.metricAttrs(p, this.rootOfStep(s)));
      }
      // A workflow closed with no end report is the tracker's sweep (or the session close): the
      // sweep case stays pending (see assumption 4 in the header).
      onWorkflowClosed(w, closing) {
        if (w.endReport === null && !closing) {
          this.pending.add(w.index);
          return;
        }
        this.finalizeWorkflow(w);
      }
      finalizePending(all) {
        for (const i of [...this.pending]) {
          const w = this.tracker.workflows()[i];
          if (all || w.endReport !== null) this.finalizeWorkflow(w);
        }
      }
      finalizeWorkflow(w) {
        if (!this.pending.delete(w.index) && this.finalized.has(w.index)) return;
        this.finalized.add(w.index);
        const span = this.workflowSpans.get(w.index);
        if (span === void 0) return;
        const { end, incomplete } = this.workflowExtent(w);
        span.setAttribute(WORKFLOW_STEPS, w.steps);
        span.setAttribute(WORKFLOW_OUTCOME, w.outcome ?? "abandoned");
        if (incomplete) span.setAttribute(SPAN_INCOMPLETE, true);
        span.end(end);
        const p = this.tracker.workflowDurationPoint(w);
        p.value = (end - w.start) / 1e3;
        this.deps.instruments.workflowDuration.record(p.value, this.metricAttrs(p, this.rootOfWorkflow(w)));
      }
      // The tracker's end/openAtEnd, except that without an end report a step opened after the sweep
      // keeps the workflow alive until its own end.
      workflowExtent(w) {
        let end = w.end ?? w.start;
        let incomplete = w.openAtEnd;
        if (w.endReport !== null) return { end, incomplete };
        for (const s of this.tracker.steps()) {
          if (s.mol !== w.mol || s.end === null) continue;
          if (s.end > end) end = s.end;
          incomplete = incomplete || s.openAtEnd;
        }
        return { end, incomplete };
      }
      recordRounds() {
        const points = this.tracker.roundsPoints();
        const firsts = [];
        const seen = /* @__PURE__ */ new Set();
        for (const s of this.tracker.steps()) {
          const k = `${s.workflow}.${s.step}\0${s.arm ?? ""}`;
          if (seen.has(k)) continue;
          seen.add(k);
          firsts.push(s);
        }
        points.forEach((p, i) => {
          const first = firsts[i];
          this.deps.instruments.stepRounds.record(
            p.value,
            this.metricAttrs(p, first === void 0 ? void 0 : this.rootOfStep(first))
          );
        });
      }
      start(name, time, attributes, parent) {
        return parent === void 0 ? this.deps.tracer.startSpan(name, { startTime: time, attributes, root: true }, ROOT_CONTEXT) : this.deps.tracer.startSpan(name, { startTime: time, attributes }, parent);
      }
      // The root of a step: its topmost workflow, or the mol-less step a nested workflow hangs from.
      rootOfStep(s) {
        if (s.mol === null) return this.stepRoot(s);
        const w = this.tracker.workflowOf(s.mol);
        return w === void 0 ? this.stepRoot(s) : this.rootOfWorkflow(w);
      }
      rootOfWorkflow(w) {
        let cur = w;
        const seen = /* @__PURE__ */ new Set();
        while (!seen.has(cur.mol)) {
          seen.add(cur.mol);
          const p = cur.parent;
          let next;
          if (p.kind === "workflow") {
            next = this.tracker.workflowOf(p.mol);
          } else if (p.kind === "step") {
            const ps = this.tracker.steps()[p.step];
            if (ps.mol === null) return this.stepRoot(ps);
            next = this.tracker.workflowOf(ps.mol);
          }
          if (next === void 0) break;
          cur = next;
        }
        return { key: `mol:${cur.mol}`, bead: cur.bead, domain: cur.domain };
      }
      stepRoot(s) {
        return { key: `step:${s.report}`, bead: s.beadToken, domain: s.domain };
      }
      // Epics are resolved once per root, and a root with a bead token shares the answer with every
      // root carrying the same token.
      async resolveEpics(root) {
        if (root.bead === null || this.epics.has(root.key)) return;
        const shared = `bead:${root.bead}`;
        const known = this.epics.get(shared);
        if (known !== void 0) {
          this.epics.set(root.key, known);
          return;
        }
        let found = {};
        try {
          found = await this.deps.identity.resolveEpics(root.bead) ?? {};
        } catch {
          found = {};
        }
        this.epics.set(shared, found);
        this.epics.set(root.key, found);
      }
      traceIdentity(root) {
        const id = this.deps.identity;
        const out = {};
        if (root.bead !== null) out[BEAD_ID] = root.bead;
        if (root.domain !== null) out[DOMAIN] = root.domain;
        const e = this.epics.get(root.key);
        if (e?.epic !== void 0) out[EPIC_ID] = e.epic;
        if (e?.epicRoot !== void 0) out[EPIC_ROOT] = e.epicRoot;
        out[HARNESS_NAME_KEY] = id.harnessName;
        if (id.harnessVersion !== void 0) out[HARNESS_VERSION] = id.harnessVersion;
        return out;
      }
      // Exactly the fold key sets: point attrs + origin + domain/epics (when known) + shachar version.
      metricAttrs(p, root) {
        const out = { ...p.attrs, [WORKFLOW_ORIGIN]: "manual" };
        if (root !== void 0) {
          if (root.domain !== null) out[DOMAIN] = root.domain;
          const e = this.epics.get(root.key);
          if (e?.epic !== void 0) out[EPIC_ID] = e.epic;
          if (e?.epicRoot !== void 0) out[EPIC_ROOT] = e.epicRoot;
        }
        if (this.deps.identity.shacharVersion !== void 0) {
          out[SHACHAR_VERSION] = this.deps.identity.shacharVersion;
        }
        return out;
      }
    };
  }
});

// src/subagents.ts
import { unlinkSync as unlinkSync3 } from "node:fs";
import { join as join6 } from "node:path";
function isPlainObject3(v) {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}
function modelPart(m) {
  if (m === void 0) return void 0;
  const i = m.indexOf("/");
  return i >= 0 ? m.slice(i + 1) : m;
}
function isBlankAction(a) {
  return a === void 0 || a === null || typeof a === "string" && a.trim() === "";
}
function isSpawnCall(input) {
  if (!isBlankAction(input.action)) return false;
  const existing = input.extensionBindings;
  return existing === void 0 || isPlainObject3(existing);
}
function stripForgedBinding(input) {
  const eb = input.extensionBindings;
  if (!isPlainObject3(eb) || !Object.hasOwn(eb, BINDING_NAMESPACE)) return;
  const rest = { ...eb };
  delete rest[BINDING_NAMESPACE];
  if (Object.keys(rest).length === 0) delete input.extensionBindings;
  else input.extensionBindings = rest;
}
function boundedPersona(agent) {
  if (typeof agent !== "string") return void 0;
  const n = Buffer.byteLength(agent, "utf8");
  return n >= 1 && n <= MAX_STR_BYTES ? agent : void 0;
}
function copyIdentity(b, id) {
  if (id.bead) b.bead = id.bead;
  if (id.run) b.run = id.run;
  if (id.domain) b.domain = id.domain;
  if (id.epic) b.epic = id.epic;
  if (id.epicRoot) b.epic_root = id.epicRoot;
  if (id.shacharVersion) b.shachar_version = id.shacharVersion;
}
function buildChildBinding(agent, spanCtx, sinkPath, pos, id) {
  const b = { depth: id.depth + 1 };
  if (spanCtx) b.traceparent = formatTraceparent(spanCtx.traceId, spanCtx.spanId);
  const persona = boundedPersona(agent);
  if (persona !== void 0) b.persona = persona;
  if (sinkPath !== null && Buffer.byteLength(sinkPath, "utf8") <= MAX_SINK_PATH_BYTES2) b.usage_sink = sinkPath;
  if (pos) {
    b.workflow = pos.workflow;
    b.step = pos.step;
    b.round = pos.round;
    if (pos.arm) b.arm = pos.arm;
  }
  copyIdentity(b, id);
  return b;
}
function spawnKeyOf(pos) {
  return { workflow: pos?.workflow ?? "", step: pos?.step ?? "", round: pos?.round, arm: pos?.arm ?? "" };
}
function isBackground(details) {
  return isPlainObject3(details) && (typeof details.asyncId === "string" || details.background === true);
}
function degradedSpanAttrs(c, spanAttrs, depth) {
  const attrs = {
    ...spanAttrs,
    [GENAI_OPERATION]: "invoke_agent",
    [GENAI_AGENT]: c.agent,
    [AGENT_DEPTH]: depth + 1,
    [AGENT_TOOL_CALLS]: c.toolCalls,
    [AGENT_SUBAGENT_CALLS]: 0,
    [AGENT_DEGRADED]: true,
    [GENAI_USAGE_INPUT]: c.usage.input,
    [GENAI_USAGE_OUTPUT]: c.usage.output,
    [GENAI_USAGE_CACHE_READ]: c.usage.cacheRead,
    [GENAI_USAGE_CACHE_CREATION]: c.usage.cacheWrite,
    [USAGE_TOTAL_INPUT]: c.usage.input,
    [USAGE_TOTAL_OUTPUT]: c.usage.output
  };
  const reqModel = modelPart(c.requestedModel ?? c.model);
  if (reqModel !== void 0) attrs[GENAI_REQUEST_MODEL] = reqModel;
  if (c.model !== void 0) {
    attrs[GENAI_RESPONSE_MODEL] = modelPart(c.model);
    const slash = c.model.indexOf("/");
    if (slash >= 0) attrs[GENAI_PROVIDER] = c.model.slice(0, slash);
  }
  if (c.thinking !== void 0) attrs[REQUEST_EFFORT] = c.thinking;
  return attrs;
}
var MAX_BINDING_BYTES, MAX_SINK_PATH_BYTES2, SubagentBridge;
var init_subagents = __esm({
  "src/subagents.ts"() {
    "use strict";
    init_attrs();
    init_contract();
    init_env();
    init_otel();
    init_usage();
    init_usage_io();
    MAX_BINDING_BYTES = 16384;
    MAX_SINK_PATH_BYTES2 = 4096;
    SubagentBridge = class {
      #d;
      #pending = /* @__PURE__ */ new Map();
      #created = [];
      constructor(deps) {
        this.#d = deps;
      }
      onToolCall(ev, spawn) {
        try {
          if (ev.toolName !== SUBAGENT_TOOL || !isPlainObject3(ev.input)) return;
          const input = ev.input;
          stripForgedBinding(input);
          if (!isSpawnCall(input)) return;
          const existing = input.extensionBindings;
          const spanCtx = spawn.toolSpan?.spanContext();
          const b = buildChildBinding(input.agent, spanCtx, this.#sinkPath(spanCtx?.spanId), spawn.position, spawn.identity);
          const next = { ...existing ?? {}, [BINDING_NAMESPACE]: buildBinding(b) };
          if (Buffer.byteLength(JSON.stringify(next), "utf8") > MAX_BINDING_BYTES) return;
          input.extensionBindings = next;
          const sinkPath = b.usage_sink ?? "";
          if (sinkPath !== "") this.#created.push(sinkPath);
          this.#pending.set(ev.toolCallId, {
            toolCallId: ev.toolCallId,
            sinkPath,
            offset: 0,
            skipping: false,
            lines: 0,
            spawnKey: spawnKeyOf(spawn.position),
            toolSpan: spawn.toolSpan,
            spanAttrs: spawn.spanAttrs,
            startTime: this.#d.now(),
            identity: spawn.identity,
            metricAttrs: spawn.metricAttrs
          });
        } catch {
        }
      }
      onToolEnd(ev) {
        try {
          this.drainAll();
          const rec2 = this.#pending.get(ev.toolCallId);
          if (!rec2) return;
          const details = isPlainObject3(ev.result) ? ev.result.details : void 0;
          if (isBackground(details)) return;
          this.#pending.delete(ev.toolCallId);
          if (rec2.lines !== 0) return;
          for (const c of degradedChildren(details)) this.#recordDegraded(c, rec2);
        } catch {
        }
      }
      // The sink file of one spawn, named after its execute_tool span (random when there is none).
      #sinkPath(spanId) {
        const d = this.#d;
        const dir = sinkDir(d.stateDir, d.tmpdir, d.uid);
        return dir === null ? null : join6(dir, `${spanId ?? d.randomHex(8)}.jsonl`);
      }
      #recordDegraded(c, rec2) {
        const d = this.#d;
        const id = rec2.identity;
        d.rollup.addDegraded(c, rec2.spawnKey);
        d.instruments.subagentCalls.add(1, {
          [GENAI_AGENT]: id.persona,
          [AGENT_CHILD]: c.agent,
          [AGENT_DEPTH]: id.depth,
          [OUTCOME]: c.outcome,
          ...rec2.metricAttrs
        });
        if (!rec2.toolSpan) return;
        const span = d.tracer.startSpan(
          `invoke_agent ${c.agent}`,
          { startTime: rec2.startTime, attributes: degradedSpanAttrs(c, rec2.spanAttrs, id.depth) },
          spanContextOf(rec2.toolSpan)
        );
        span.end(d.now());
      }
      drainAll() {
        try {
          const d = this.#d;
          for (const rec2 of this.#pending.values()) {
            if (rec2.sinkPath === "") continue;
            const r = readSinkSince(rec2.sinkPath, rec2.offset, rec2.skipping);
            rec2.offset = r.offset;
            rec2.skipping = r.skipping;
            for (const line of r.lines) {
              d.rollup.addChild(line, rec2.spawnKey);
              rec2.lines++;
              d.instruments.subagentCalls.add(1, {
                [GENAI_AGENT]: rec2.identity.persona,
                [AGENT_CHILD]: line.persona || "subagent",
                [AGENT_DEPTH]: rec2.identity.depth,
                [OUTCOME]: "ok",
                ...rec2.metricAttrs
              });
            }
          }
        } catch {
        }
      }
      cleanup() {
        for (const p of this.#created) {
          try {
            unlinkSync3(p);
          } catch {
          }
        }
      }
    };
  }
});

// src/watchdog.ts
var Watchdog;
var init_watchdog = __esm({
  "src/watchdog.ts"() {
    "use strict";
    Watchdog = class {
      calls = /* @__PURE__ */ new Map();
      intervalHandle = void 0;
      options;
      constructor(options) {
        this.options = options;
      }
      start() {
        if (this.intervalHandle !== void 0) {
          return;
        }
        const intervalMs = this.options.intervalMs ?? 3e4;
        const setIntervalFn = this.options.setInterval ?? globalThis.setInterval;
        this.intervalHandle = setIntervalFn(() => {
          this.tick();
        }, intervalMs);
        if (this.intervalHandle && typeof this.intervalHandle.unref === "function") {
          this.intervalHandle.unref();
        }
      }
      stop() {
        if (this.intervalHandle === void 0) {
          return;
        }
        const clearIntervalFn = this.options.clearInterval ?? globalThis.clearInterval;
        clearIntervalFn(this.intervalHandle);
        this.intervalHandle = void 0;
      }
      begin(id, agent, tool, data) {
        const now = this.options.now();
        this.calls.set(id, {
          id,
          agent,
          tool,
          start: now,
          data,
          fired: 0,
          longRunning: false
        });
      }
      end(id) {
        const call = this.calls.get(id);
        this.calls.delete(id);
        return call;
      }
      tick() {
        const now = this.options.now();
        for (const call of this.calls.values()) {
          const elapsedMs = now - call.start;
          const k = Math.floor(elapsedMs / (this.options.thresholdSeconds * 1e3));
          if (k > call.fired) {
            call.fired = k;
            call.longRunning = true;
            const elapsedSeconds = Math.floor(elapsedMs / 1e3);
            try {
              this.options.onLongRunning(call, elapsedSeconds);
            } catch {
            }
          }
        }
      }
      inFlight() {
        return Array.from(this.calls.values());
      }
      longestByAgentTool() {
        const now = this.options.now();
        const byKey = /* @__PURE__ */ new Map();
        for (const call of this.calls.values()) {
          const key = `${call.agent}|${call.tool}`;
          const elapsedMs = now - call.start;
          const elapsedSeconds = elapsedMs / 1e3;
          const existing = byKey.get(key);
          if (!existing || elapsedSeconds > existing.elapsedSeconds) {
            byKey.set(key, {
              agent: call.agent,
              tool: call.tool,
              elapsedSeconds,
              call
            });
          }
        }
        return Array.from(byKey.values());
      }
    };
  }
});

// src/startup.ts
import { randomBytes as randomBytes3 } from "node:crypto";
async function resolveShacharVersion(s) {
  const fromResource = short(s.ra[SHACHAR_VERSION]) ?? s.binding?.shachar_version;
  if (fromResource !== void 0) return fromResource;
  return s.mode.kind === "manual" ? shacharVersion(s.env, s.deps.run) : void 0;
}
function resources(s) {
  const traceResource = {
    ...s.ra,
    [SERVICE_NAME_KEY]: SERVICE_NAME,
    [COMPONENT]: COMPONENT_AGENT,
    [HARNESS_NAME_KEY]: HARNESS_NAME
  };
  if (s.harnessVersion !== void 0) traceResource[HARNESS_VERSION] = s.harnessVersion;
  if (s.shacharVer !== void 0) traceResource[SHACHAR_VERSION] = s.shacharVer;
  const metricResource = { ...traceResource };
  delete metricResource[BEAD_ID];
  delete metricResource[RUN_ID];
  return { traceResource, metricResource };
}
function startWatchdog(s, ins) {
  const wd = new Watchdog({
    thresholdSeconds: stuckSeconds(s.env),
    now: s.now,
    onLongRunning: (call, elapsed) => onLongRunning(s, call, elapsed),
    setInterval: s.deps.setInterval,
    clearInterval: s.deps.clearInterval
  });
  s.watchdog = wd;
  ins.inFlight.addCallback((obs) => {
    try {
      for (const g of wd.longestByAgentTool()) {
        obs.observe(g.elapsedSeconds, {
          [GENAI_AGENT]: g.agent,
          [GENAI_TOOL_NAME]: g.tool,
          ...g.call.data.snap.metricAttrs
        });
      }
    } catch {
    }
  });
  wd.start();
}
function startBridge(s, p, ins) {
  s.bridge = new SubagentBridge({
    tracer: p.tracer,
    instruments: ins,
    rollup: s.rollup,
    stateDir: str(s.env.TEVEL_SCHEDULER_STATE_DIR),
    tmpdir: s.deps.tmpdir,
    uid: s.deps.uid,
    now: s.now,
    randomHex: (n) => randomBytes3(n).toString("hex")
  });
}
function startManual(s, p, ins) {
  try {
    const path3 = createPositionFile(s.deps.tmpdir, s.deps.uid);
    s.positionPath = path3;
    s.env.TEVEL_TELEMETRY_POSITION_FILE = path3;
    s.reader = new PositionFileReader(path3);
    s.manual = new ManualTraces({
      tracer: p.tracer,
      instruments: ins,
      identity: {
        harnessName: HARNESS_NAME,
        harnessVersion: s.harnessVersion,
        shacharVersion: s.shacharVer,
        resolveEpics: (b) => resolveEpics(b, s.env, s.deps.run)
      }
    });
  } catch {
  }
}
function startInvokeSpan(s, p, b) {
  const tp = parseTraceparent(b.traceparent);
  if (tp === null) return;
  s.invokeSpan = p.tracer.startSpan(
    `invoke_agent ${agentName(s)}`,
    { startTime: s.sessionStart },
    remoteParentContext(tp.traceId, tp.spanId)
  );
}
function startPositionSource(s, p, ins) {
  if (s.mode.kind === "scheduler") {
    const j = str(s.env.TEVEL_SCHEDULER_JOURNAL);
    if (j !== void 0) s.journal = new JournalTail(j);
  } else if (s.mode.kind === "manual") {
    startManual(s, p, ins);
  } else {
    startInvokeSpan(s, p, s.mode.binding);
  }
}
async function sessionStart(s) {
  if (s.started) return;
  s.started = true;
  s.sessionStart = s.now();
  s.shacharVer = await resolveShacharVersion(s);
  const p = createProviders({ ...resources(s), signals: s.endpoints.signals, otlp: s.otlp, env: s.env, test: s.deps.test });
  s.providers = p;
  const ins = createInstruments(p.meter);
  s.instruments = ins;
  startWatchdog(s, ins);
  startBridge(s, p, ins);
  startPositionSource(s, p, ins);
  s.deps.onProviders?.(p);
}
var init_startup = __esm({
  "src/startup.ts"() {
    "use strict";
    init_attrs();
    init_contract();
    init_env();
    init_lookups();
    init_manual();
    init_otel();
    init_session();
    init_sources();
    init_subagents();
    init_tool_hooks();
    init_watchdog();
  }
});

// src/adapter.ts
var adapter_exports = {};
__export(adapter_exports, {
  default: () => register
});
import { tmpdir as osTmpdir } from "node:os";
function runsOutsideSession(name) {
  return name === "session_start" || name === "before_agent_start";
}
function defaults() {
  return {
    env: process.env,
    readOTLPFile: (env) => readOTLPFile(otlpFilePath(env)),
    now: Date.now,
    tmpdir: osTmpdir(),
    uid: process.getuid?.(),
    run: defaultRunner,
    stderr: (s) => {
      try {
        process.stderr.write(s);
      } catch {
      }
    },
    flushBudgetMs: 2e3
  };
}
function withOwnSinkOnly(b, deps) {
  if (b?.usage_sink === void 0) return b;
  const stateDir = deps.env.TEVEL_SCHEDULER_STATE_DIR || void 0;
  if (!isOwnSinkPath(b.usage_sink, stateDir, deps.tmpdir, deps.uid)) delete b.usage_sink;
  return b;
}
function resolveEndpoints(deps) {
  if (sdkDisabled(deps.env)) return void 0;
  const file = deps.readOTLPFile(deps.env);
  const otlp = resolveOTLP(deps.env, file);
  if (otlp.problem !== void 0) deps.stderr(problemLine(otlp.problem));
  const es = endpointState(withFileValues(deps.env, otlp));
  if (!es.enabled && es.invalidVariable === void 0) return void 0;
  const proto = protocolProblem(otlp, file.path);
  if (proto !== void 0) {
    deps.stderr(`tevel-telemetry: ${proto}; telemetry disabled
`);
    return void 0;
  }
  if (es.invalidVariable !== void 0) {
    const fromFile = es.invalidVariable === OTLP_ENDPOINT && otlp.endpoint.source === "file";
    const from = fromFile ? ` from ${file.path}` : "";
    deps.stderr(`tevel-telemetry: ${es.invalidVariable}${from} is not a valid OTLP endpoint; telemetry disabled
`);
    return void 0;
  }
  return { es, otlp };
}
async function register(pi, partial) {
  const deps = { ...defaults(), ...partial ?? {} };
  const resolved = resolveEndpoints(deps);
  if (resolved === void 0) return;
  const { es, otlp } = resolved;
  const binding = withOwnSinkOnly(readBinding(deps.env), deps);
  const mode = resolveMode(deps.env, binding);
  const s = createSession(deps, es, otlp, binding, mode, parseResourceAttributes(deps.env.OTEL_RESOURCE_ATTRIBUTES));
  for (const name of EVENTS) {
    const hook = HOOKS[name];
    pi.on(name, async (ev, ctx) => {
      try {
        if (!runsOutsideSession(name) && (!s.started || s.stopped)) return void 0;
        await hook(s, ev, ctx);
      } catch {
      }
      return void 0;
    });
  }
}
var EVENTS, HOOKS;
var init_adapter = __esm({
  "src/adapter.ts"() {
    "use strict";
    init_chat_hooks();
    init_env();
    init_lookups();
    init_otel();
    init_otlpfile();
    init_session();
    init_shutdown();
    init_startup();
    init_tool_hooks();
    init_usage_io();
    EVENTS = [
      "session_start",
      "before_agent_start",
      "message_start",
      "message_end",
      "tool_execution_start",
      "tool_call",
      "tool_execution_end",
      "session_shutdown"
    ];
    HOOKS = {
      session_start: (s) => sessionStart(s),
      before_agent_start: (s, ev) => beforeAgentStart(s, ev),
      message_start: (s, ev) => messageStart(s, ev),
      message_end: (s, ev, ctx) => messageEnd(s, ev, ctx),
      tool_execution_start: (s, ev) => toolStart(s, ev),
      tool_call: (s, ev) => toolCall(s, ev),
      tool_execution_end: (s, ev, ctx) => toolEnd(s, ev, ctx),
      session_shutdown: (s) => shutdown(s)
    };
  }
});

// index.ts
init_attrs();
var LOAD_FAILED = "tevel-telemetry: the adapter failed to load; telemetry disabled\n";
var HARNESS_MODULE = ["@earendil-works", "pi-coding-agent"].join("/");
var warned = false;
async function harnessVersion(importHarness, specifier = HARNESS_MODULE) {
  const imp = importHarness ?? (() => import(specifier));
  try {
    const mod = await imp();
    const v = mod?.VERSION;
    if (typeof v !== "string") return void 0;
    const n = Buffer.byteLength(v, "utf8");
    return n >= 1 && n <= MAX_STR_BYTES ? v : void 0;
  } catch {
    return void 0;
  }
}
async function load(pi, importAdapter = () => Promise.resolve().then(() => (init_adapter(), adapter_exports)), importHarness) {
  let mod;
  try {
    mod = await importAdapter();
    if (typeof mod?.default !== "function") throw new Error("no adapter");
  } catch {
    if (!warned) {
      warned = true;
      try {
        process.stderr.write(LOAD_FAILED);
      } catch {
      }
    }
    return;
  }
  try {
    const version = await harnessVersion(importHarness);
    await mod.default(pi, version === void 0 ? {} : { harnessVersion: version });
  } catch {
  }
}
function index_default(pi) {
  return load(pi);
}
export {
  HARNESS_MODULE,
  index_default as default,
  harnessVersion,
  load
};
