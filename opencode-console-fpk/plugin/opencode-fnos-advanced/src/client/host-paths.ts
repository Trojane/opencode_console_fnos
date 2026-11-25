/**
 * opencode's host-path bridge.
 *
 * opencode decides between "upload these bytes" and "insert an `@path` reference"
 * from `globalThis.__DSH_HOST_PATHS__.pathFor(file)`. The plugin maps the empty
 * `File` objects it hands to the composer back to their real fnOS path.
 *
 * The composer captures the bridge object once, when its slot is injected, so
 * this module installs (or patches) the bridge at plugin load time — long before
 * a file is picked. Replacing a bridge that opencode Desktop already installed would
 * leave opencode holding the old object, hence the in-place patch.
 */

export interface HostPathBridge {
  /** Marker so a second evaluation reuses the same bridge. */
  __opencodeFnosAdvanced?: boolean;
  /** The store this plugin adds entries to. */
  __opencodeFnosFiles?: WeakMap<File, string>;
  pathFor?: (file: File) => string;
}

/** Files created by this plugin, when no bridge was installed yet. */
const pluginPaths = new WeakMap<File, string>();

/** The store the bridge opencode captured actually reads. */
let activeStore: WeakMap<File, string> = pluginPaths;

/** Remember the fnOS path behind a `File` handed to the composer. */
export function setHostPath(file: File, path: string): void {
  activeStore.set(file, path);
}

/**
 * Install the bridge, or patch the one another shell installed in place.
 * Returns the bridge that opencode will read.
 */
export function ensureHostPathBridge(): HostPathBridge {
  const existing = globalThis.__DSH_HOST_PATHS__;

  if (existing && existing.__opencodeFnosAdvanced) {
    activeStore = existing.__opencodeFnosFiles || activeStore;
    return existing;
  }

  // Patch a bridge that another shell (opencode Desktop) installed *in place*:
  // opencode captures that exact object when the composer mounts, so replacing it
  // with a wrapper would leave the captured reference without our files.
  if (existing && typeof existing === 'object') {
    const original = typeof existing.pathFor === 'function' ? existing.pathFor : null;
    const store = existing.__opencodeFnosFiles || new WeakMap<File, string>();
    try {
      existing.pathFor = function pathFor(file: File): string {
        const own = store.get(file);
        if (own) return own;
        try {
          return original ? original.call(existing, file) : '';
        } catch {
          return '';
        }
      };
      existing.__opencodeFnosFiles = store;
      existing.__opencodeFnosAdvanced = true;
      activeStore = store;
      return existing;
    } catch { /* frozen object: fall back to a wrapper */ }
  }

  const bridge: HostPathBridge = {
    __opencodeFnosAdvanced: true,
    __opencodeFnosFiles: pluginPaths,
    pathFor(file: File): string {
      const own = pluginPaths.get(file);
      if (own) return own;
      try {
        return existing && typeof existing.pathFor === 'function' ? existing.pathFor(file) : '';
      } catch {
        return '';
      }
    },
  };

  try {
    globalThis.__DSH_HOST_PATHS__ = bridge;
  } catch { /* frozen global */ }
  activeStore = pluginPaths;
  return bridge;
}

/** Hand `files` to opencode's hidden composer input as a real drop would. */
export function dispatchComposerFiles(input: HTMLInputElement, files: File[]): void {
  const transfer = new DataTransfer();
  for (const file of files) transfer.items.add(file);

  input.files = transfer.files;
  input.dispatchEvent(new Event('change', { bubbles: true }));
}
