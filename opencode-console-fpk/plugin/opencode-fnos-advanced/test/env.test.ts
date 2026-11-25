import assert from 'node:assert/strict';
import test from 'node:test';
import {
  FNOS_APP_NATIVE_DIRECTORY_FIX,
  fnosAppNeedsWebDirectoryAuth,
  fnosAppVersion,
  isConsoleEmbeddedOpencode,
  isConsoleEmbeddedPath,
  isFnosApp,
  isFnosAppAtLeast,
} from '../src/client/env.ts';

const appUa = (version: string) => 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) '
  + 'AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 '
  + `FNOS/1.2.1010 FNAppType/iOS FNAppVer/${version}`;

test('recognizes the fnOS app WebView on iOS and Android', () => {
  assert.equal(isFnosApp(
    'Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) AppleWebKit/605.1.15 '
    + '(KHTML, like Gecko) Mobile/15E148 FNOS/1.2.0800 FNAppType/iOS FNAppVer/1.37.3',
  ), true);
  assert.equal(isFnosApp(
    'Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) '
    + 'Chrome/140.0.0.0 Mobile Safari/537.36 FNAppType/Android FNAppVer/1.37.3',
  ), true);
});

test('plain browsers and the fnOS desktop iframe are not the app WebView', () => {
  assert.equal(isFnosApp('Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15'), false);
  assert.equal(isFnosApp(''), false);
  assert.equal(isFnosApp('Mozilla/5.0 (iPhone) FNOS/1.2.0800 Mobile/15E148'), false);
});

test('reads the app version from the WebView UA', () => {
  assert.equal(fnosAppVersion(appUa('1.37.3')), '1.37.3');
  assert.equal(fnosAppVersion('Mozilla/5.0 (Linux; Android 15) FNAppType/Android FNAppVer/1.38'), '1.38');
  assert.equal(fnosAppVersion('Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)'), null);
  assert.equal(fnosAppVersion('Mozilla/5.0 FNAppType/iOS'), null);
});

test('compares app versions numerically, not as strings', () => {
  // 1.37.10 比 1.38.0 老（字符串比较会得出相反结论）。
  assert.equal(isFnosAppAtLeast('1.38.0', appUa('1.37.10')), false);
  assert.equal(isFnosAppAtLeast('1.38.0', appUa('1.37.3')), false);
  assert.equal(isFnosAppAtLeast('1.38.0', appUa('1.38')), true);
  assert.equal(isFnosAppAtLeast('1.38.0', appUa('1.38.0')), true);
  assert.equal(isFnosAppAtLeast('1.38.0', appUa('1.38.0.1')), true);
  assert.equal(isFnosAppAtLeast('1.38.0', appUa('1.39.0')), true);
  // 没有版本号就不是「够新」：调用方据此决定要不要走修复后的路径。
  assert.equal(isFnosAppAtLeast('1.38.0', 'Mozilla/5.0 (Macintosh)'), false);
});

test('keeps the web directory workaround only for app builds before 1.38.0', () => {
  assert.equal(FNOS_APP_NATIVE_DIRECTORY_FIX, '1.38.0');
  assert.equal(fnosAppNeedsWebDirectoryAuth(appUa('1.37.3')), true);
  assert.equal(fnosAppNeedsWebDirectoryAuth(appUa('1.38.0')), false);
  assert.equal(fnosAppNeedsWebDirectoryAuth(appUa('1.38.1')), false);
  // 不是 App：走桌面/浏览器分支，与这个兼容开关无关。
  assert.equal(fnosAppNeedsWebDirectoryAuth('Mozilla/5.0 (Macintosh)'), false);
  // App 但 UA 里没有版本号：保守走网页授权，绝不尝试可能坏掉的原生选择器。
  assert.equal(fnosAppNeedsWebDirectoryAuth('Mozilla/5.0 FNAppType/iOS'), true);
});

test('recognizes the console-embedded opencode by its parent page, not by the mount path', () => {
  // 控制台 iframe：父页面就是同一 base 下的控制台 SPA。
  assert.equal(isConsoleEmbeddedPath('/app/Opencode/opencode/', '/app/Opencode/'), true);
  assert.equal(isConsoleEmbeddedPath('/app/Opencode/opencode/session/1', '/app/Opencode/'), true);
  assert.equal(isConsoleEmbeddedPath('/app/Opencode/opencode', '/app/Opencode'), true);
  // 父页面是 fnOS 外壳（图标入口）：不是内嵌，保留原生桥接。
  assert.equal(isConsoleEmbeddedPath('/app/Opencode/opencode/', '/'), false);
  assert.equal(isConsoleEmbeddedPath('/app/Opencode/opencode/', '/index'), false);
  // 父页面跨源读不到：按内嵌处理（宁可按无桥接）。
  assert.equal(isConsoleEmbeddedPath('/app/Opencode/opencode/', null), true);
  // 不是 <base>/opencode 形态：认不出，按非内嵌处理。
  assert.equal(isConsoleEmbeddedPath('/app/Opencode/', '/app/Opencode/'), false);
  assert.equal(isConsoleEmbeddedPath('/', '/'), false);
});

test('recognizes the console-embedded opencode when the console is mounted at the site root', () => {
  // AdminBaseURL 为空时 opencode 就挂在 /opencode/：base 是合法的空串，不能和「认不出」混为一谈。
  assert.equal(isConsoleEmbeddedPath('/opencode/', '/'), true);
  assert.equal(isConsoleEmbeddedPath('/opencode/session/1', '/index.html'), true);
  assert.equal(isConsoleEmbeddedPath('/opencode/', '/?view=overview'), true);
  assert.equal(isConsoleEmbeddedPath('/opencode/', null), true);
  // 路径里没有 /opencode 段时仍然认不出。
  assert.equal(isConsoleEmbeddedPath('/api/x', '/'), false);
});

test('isConsoleEmbeddedOpencode reads the parent window path at runtime', () => {
  const g = globalThis as { window?: unknown };
  const prev = g.window;
  try {
    const embedded: any = { location: { pathname: '/app/Opencode/opencode/' } };
    embedded.parent = { location: { pathname: '/app/Opencode/' } };
    g.window = embedded;
    assert.equal(isConsoleEmbeddedOpencode(), true);

    // 顶层窗口（App 图标入口直接加载 / 浏览器新标签页）不是内嵌。
    const top: any = { location: { pathname: '/app/Opencode/opencode/' } };
    top.parent = top;
    g.window = top;
    assert.equal(isConsoleEmbeddedOpencode(), false);

    // 父页面跨源、读不到 location：按内嵌处理（宁可按无宿主桥接）。
    const cross: any = { location: { pathname: '/app/Opencode/opencode/' } };
    cross.parent = { get location(): any { throw new Error('cross-origin'); } };
    g.window = cross;
    assert.equal(isConsoleEmbeddedOpencode(), true);
  } finally {
    g.window = prev;
  }
});
