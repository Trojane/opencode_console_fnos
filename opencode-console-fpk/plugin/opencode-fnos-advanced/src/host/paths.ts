/**
 * Filesystem locations shared by the host routes.
 *
 * Everything the plugin reads or writes lives under opencode's own home; the location
 * follows `DSH_HOME` because opencode itself does (Opencode may run with a home other
 * than `~/.opencode`).
 */
import { homedir } from 'node:os';
import { join, resolve, sep } from 'node:path';

/** Resolved opencode home directory. */
export function opencodeHome(): string {
  return resolve(process.env.DSH_HOME || join(homedir(), '.opencode'));
}

/** Whether `child` is `parent` or below it (no `..`-free prefix confusion). */
export function isInsidePath(child: string, parent: string): boolean {
  return child === parent || child.startsWith(parent.endsWith(sep) ? parent : `${parent}${sep}`);
}

/** Any `.hidden` segment (`.` / `..` excluded) makes a path unreadable here. */
export function hasHiddenSegment(value: string): boolean {
  return value.split(sep).some((segment) => segment.startsWith('.') && segment !== '.' && segment !== '..');
}

/** `errno` code of an unknown thrown value, if it has one. */
export function errorCode(error: unknown, fallback: string): string {
  const code = (error as NodeJS.ErrnoException | null | undefined)?.code;
  return typeof code === 'string' && code ? code : fallback;
}

/** A thrown value as display text. */
export function errorMessage(error: unknown, fallback: string): string {
  return error instanceof Error && error.message ? error.message : fallback;
}
