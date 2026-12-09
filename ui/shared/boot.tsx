// boot mounts a view: a skeleton rendered synchronously before the bridge
// connects (zero state; the inline card's first size-changed measures it),
// then the view inside an error boundary once the host answered.
import "./nojit";
import {
  Component,
  createContext,
  useCallback,
  useContext,
  useEffect,
  useRef,
  useState,
  useSyncExternalStore,
  type ErrorInfo,
  type ReactNode,
} from "react";
import { createRoot } from "react-dom/client";
import { flushSync } from "react-dom";
import { createBridge, type Bridge, type HostEvents, type ViewName } from "./bridge";
import { mark, probe, recordError } from "./probe";
import type { CallResult } from "./types";

const BridgeContext = createContext<Bridge | null>(null);

export function useBridge(): Bridge {
  const b = useContext(BridgeContext);
  if (!b) throw new Error("useBridge outside boot()");
  return b;
}

/** useHostEvents returns the latest tool input/result/theme the host sent. */
export function useHostEvents(): HostEvents {
  const b = useBridge();
  return useSyncExternalStore(b.subscribe, b.events, b.events);
}

export interface ToolState<T> {
  data?: T;
  text: string;
  error?: string;
  loading: boolean;
  /** reload runs the call again; resolves with its result. */
  reload: () => Promise<CallResult<T>>;
}

/** useTool calls an app tool whenever key changes (key = JSON of args by
 * default) and keeps the last good data while a reload is in flight. A
 * stale response (args changed meanwhile) is dropped. skip defers the call. */
export function useTool<T>(name: string, args: Record<string, unknown>, opts: { skip?: boolean } = {}): ToolState<T> {
  const bridge = useBridge();
  const key = JSON.stringify(args);
  const [st, setSt] = useState<{ data?: T; text: string; error?: string; loading: boolean }>({ text: "", loading: !opts.skip });
  const seq = useRef(0);
  const argsRef = useRef(args);
  argsRef.current = args;

  const run = useCallback(async (): Promise<CallResult<T>> => {
    const n = ++seq.current;
    setSt((s) => ({ ...s, loading: true }));
    const r = await bridge.call<T>(name, argsRef.current);
    if (n === seq.current) {
      setSt((s) => (r.ok ? { data: r.data, text: r.text, loading: false } : { data: s.data, text: r.text, error: r.error, loading: false }));
    }
    return r;
  }, [bridge, name]);

  useEffect(() => {
    if (opts.skip) return;
    void run();
    // key captures args; run is stable per (bridge, name).
  }, [run, key, opts.skip]);

  return { ...st, reload: run };
}

class Boundary extends Component<{ children: ReactNode }, { error?: Error }> {
  state: { error?: Error } = {};
  static getDerivedStateFromError(error: Error) {
    return { error };
  }
  componentDidCatch(error: Error, info: ErrorInfo) {
    recordError(`${error.message}${info.componentStack ? `\n${info.componentStack.slice(0, 500)}` : ""}`);
  }
  render() {
    if (this.state.error) {
      return (
        <div className="x-error" role="alert">
          <strong>This view failed.</strong> {this.state.error.message}
          <div>
            <button type="button" className="x-btn" onClick={() => this.setState({ error: undefined })}>
              Try again
            </button>
          </div>
        </div>
      );
    }
    return this.props.children;
  }
}

export interface BootOptions {
  /** Auto-resize the frame to the content (inline card). */
  autoResize?: boolean;
  /** What renders before the host connects. */
  skeleton?: ReactNode;
}

export function boot(view: ViewName, App: () => ReactNode, opts: BootOptions = {}): void {
  const el = document.getElementById("root");
  if (!el) throw new Error("no #root element");
  document.documentElement.dataset.view = view;
  const root = createRoot(el);
  // Synchronous first paint: the frame has a stable size before any call.
  flushSync(() => root.render(opts.skeleton ?? <Skeleton />));
  mark("skeleton");
  createBridge(view, opts.autoResize ?? false).then(
    (bridge) => {
      root.render(
        <BridgeContext.Provider value={bridge}>
          <Boundary>
            <App />
          </Boundary>
        </BridgeContext.Provider>,
      );
      probe().ready = true;
      mark("ready");
    },
    (e: unknown) => {
      recordError(e);
      root.render(
        <div className="x-error" role="alert">
          <strong>agy-x could not connect to the host.</strong> {e instanceof Error ? e.message : String(e)}
        </div>,
      );
    },
  );
}

export function Skeleton({ lines = 3 }: { lines?: number }) {
  return (
    <div className="x-skeleton" aria-busy="true" aria-label="Loading">
      {Array.from({ length: lines }, (_, i) => (
        <div key={i} className="x-skel-line" style={{ width: `${90 - i * 18}%` }} />
      ))}
    </div>
  );
}
