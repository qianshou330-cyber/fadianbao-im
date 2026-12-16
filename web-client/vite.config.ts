import { readFileSync } from 'fs';
import { dirname, resolve } from 'path';
import type { NormalizedOutputOptions, OutputBundle, PluginContext } from 'rolldown';
import { bundleStats } from 'rollup-plugin-bundle-stats';
import { visualizer } from 'rollup-plugin-visualizer';
import { fileURLToPath } from 'url';
import { defineConfig, loadEnv, normalizePath, type Plugin, type PluginOption, type UserConfig } from 'vite';
import { type Target, viteStaticCopy } from 'vite-plugin-static-copy';
import { watchAndRun } from 'vite-plugin-watch-and-run';

import browserslistToEsbuild from './plugins/browserslistToEsbuild.ts';
import buildGitInfoPlugin from './plugins/gitInfo.ts';
import buildWebManifestPlugin from './plugins/webManifest.ts';
import { createWidgetSandbox } from './src/lib/widget-sandbox/vite.ts';
import packageJson from './package.json' with { type: 'json' };

const DIR_NAME = dirname(fileURLToPath(import.meta.url));
const PRODUCTION_URL = 'https://aiwl2027.com/';

const { version: APP_VERSION } = packageJson;
const BUNDLE_STATS_OUT_DIR = 'bundle-stats';
const DEFAULT_BUNDLE_STATS_BASELINE_FILE = 'baseline.json';
const BUNDLE_STATS_VISUALIZER_FILE = 'visualizer.html';
const WORKER_BUNDLE_COLLECTOR_PLUGIN_NAME = 'telegram:collect-worker-report-bundle';
const BUNDLE_REPORT_PLUGIN_SUFFIX = ':with-workers';
const DEV_SERVER_WATCH_IGNORES = [
  '**/.cache/**',
  '**/dist/**',
  '**/tauri/target/**',
];
const DEV_BUNDLE_WARMUP_CLIENT_FILES = [
  'src/bundles/auth.ts',
  'src/bundles/main.ts',
  'src/bundles/extra.ts',
  'src/bundles/calls.ts',
  'src/bundles/stars.ts',
];
const IMAGE_ASSET_RE = /\.(?:avif|gif|jpe?g|png|svg|webp)$/i;
const WATCHED_STATIC_COPY_TARGETS: Target[] = [
  {
    src: normalizePath(resolve(DIR_NAME, 'node_modules/opus-recorder/dist/decoderWorker.min.wasm')),
    dest: 'assets',
    rename: { stripBase: true },
  },
];
const UNWATCHED_STATIC_COPY_TARGETS: Target[] = [
  {
    src: normalizePath(resolve(DIR_NAME, 'node_modules/emoji-data-ios/img-apple-64/**/*')),
    dest: '.',
    rename: { stripBase: 2 },
  },
  {
    src: normalizePath(resolve(DIR_NAME, 'node_modules/emoji-data-ios/img-apple-160/**/*')),
    dest: '.',
    rename: { stripBase: 2 },
  },
];

type BundleReportPlugin = {
  name: string;
  generateBundle?: unknown;
};

type BundleReportHook = (
  this: PluginContext,
  outputOptions: NormalizedOutputOptions,
  bundle: OutputBundle,
  isWrite: boolean,
) => void | Promise<void>;

export default defineConfig(async ({ mode }): Promise<UserConfig> => {
  const env = loadEnv(mode, process.cwd(), '');
  setViteEnv(env);
  const {
    HEAD = '',
    BUNDLE_STATS: bundleStatsValue = '',
    BUNDLE_STATS_BASELINE_PATH: bundleStatsBaselinePath = '',
    BUNDLE_STATS_VISUALIZER: bundleStatsVisualizerValue = '',
    HTTPS_CERT_PATH: httpsCertPath = '',
    HTTPS_KEY_PATH: httpsKeyPath = '',
  } = env;
  const appEnv = env.APP_ENV || (mode === 'development' ? 'development' : 'production');
  const defaultAppTitle = `发电报${appEnv !== 'production' ? ' Beta' : ''}`;
  const baseUrl = env.BASE_URL || PRODUCTION_URL;
  const appTitle = env.APP_TITLE || defaultAppTitle;
  const isProductionApp = appEnv === 'production';
  const appleIcon = isProductionApp ? 'apple-touch-icon' : 'apple-touch-icon-dev';
  const publicUrl = new URL(baseUrl.endsWith('/') ? baseUrl : `${baseUrl}/`);
  const socialImageUrl = new URL(isProductionApp ? 'icon-512x512.png' : 'icon-dev-512x512.png', publicUrl).href;
  const widgetSandbox = await createWidgetSandbox();
  const csp = buildCsp(appEnv);
  const responseHeaders = {
    'Content-Security-Policy': csp,
    'Service-Worker-Allowed': '/',
  };
  const isDevelopmentMode = mode === 'development';
  const telegramApiId = env.TELEGRAM_API_ID || '1';
  const telegramApiHash = env.TELEGRAM_API_HASH || 'fadianbao-private-v3';
  const workerReportBundles: OutputBundle[] = [];
  const plugins: PluginOption[] = [
    widgetSandbox.plugin,
    buildGitInfoPlugin({
      appEnv,
      head: HEAD,
      isDevelopmentMode,
      rootDir: DIR_NAME,
    }),
    buildWebManifestPlugin({
      // Matches the identity browsers already derive from `start_url` for installed production apps
      id: isProductionApp ? publicUrl.pathname : undefined,
      isProductionApp,
    }),
    viteStaticCopy({ targets: WATCHED_STATIC_COPY_TARGETS }),
    viteStaticCopy({
      targets: UNWATCHED_STATIC_COPY_TARGETS,
      watch: {
        options: {
          ignored: '**/*',
        },
      },
    }),
    isDevelopmentMode && watchAndRun([
      {
        name: 'lang',
        watch: buildProjectPath('src/assets/localization/fallback.strings'),
        watchFile: (filePath) => Promise.resolve(isProjectFile(filePath, 'src/assets/localization/fallback.strings')),
        run: 'npm run lang:ts',
      },
      {
        name: 'gramjs',
        watch: buildProjectPath('src/lib/gramjs/tl/static'),
        watchFile: (filePath) => Promise.resolve(isPathInsideProjectDirectory(filePath, 'src/lib/gramjs/tl/static')),
        run: 'npm run gramjs:tl',
      },
      {
        name: 'icons',
        watch: buildProjectPath('src/assets/font-icons'),
        watchFile: (filePath) => Promise.resolve(isPathInsideProjectDirectory(filePath, 'src/assets/font-icons')),
        run: 'npm run icons:build',
      },
    ]),
  ];

  if (bundleStatsVisualizerValue === '1') {
    plugins.push(createBundleReportPlugin(visualizer((outputOptions) => ({
      filename: resolve(
        DIR_NAME,
        outputOptions.dir ?? '',
        BUNDLE_STATS_OUT_DIR,
        BUNDLE_STATS_VISUALIZER_FILE,
      ),
      open: true,
      template: 'treemap',
    })), workerReportBundles));
  }

  if (bundleStatsValue === '1') {
    plugins.push(createBundleReportPlugin(bundleStats({
      html: true,
      json: true,
      compare: Boolean(bundleStatsBaselinePath),
      baseline: !bundleStatsBaselinePath, // For master branch upload
      baselineFilepath: bundleStatsBaselinePath || DEFAULT_BUNDLE_STATS_BASELINE_FILE,
      outDir: BUNDLE_STATS_OUT_DIR,
    }), workerReportBundles));

    if (bundleStatsBaselinePath) {
      // Write current PR stats for the compact GitHub comment
      plugins.push(createBundleReportPlugin(bundleStats({
        html: false,
        json: false,
        compare: false,
        baseline: true,
        baselineFilepath: DEFAULT_BUNDLE_STATS_BASELINE_FILE,
        outDir: BUNDLE_STATS_OUT_DIR,
        silent: true,
      }), workerReportBundles));
    }
  }

  const shouldCollectWorkerReportBundles = bundleStatsVisualizerValue === '1' || bundleStatsValue === '1';

  const fdbAppVersion = env.FDB_APP_VERSION || process.env.FDB_APP_VERSION || '4.6.10';
  plugins.push({
    name: 'fdb-version-manifest',
    generateBundle() {
      this.emitFile({
        type: 'asset',
        fileName: 'fdb-version.json',
        source: JSON.stringify({
          version: fdbAppVersion,
          buildTime: new Date().toISOString(),
          changelog: 'v4.6.10：全仓深水区 20 P0 + 25 P1 彻底清零（修复生产 PostgreSQL 媒体鉴权列漂移、封堵上传/图片 OOM 炸弹与跨用户越权、恢复 Web 多标签页实时同步与 Service Worker 防投毒、消除 iOS 刚锁屏 30-120s 推送盲窗并补齐相册推送/角标/后台通道自检、上线企业自签小程序 SHA-256 指纹钉扎与管理后台 CSP/sessionStorage 安全加固）',
        }, null, 2),
      });
    },
  });

  setViteEnv({
    TG_APP_ENV: appEnv,
    TG_APP_NAME: env.APP_NAME || '发电报',
    TG_APP_TITLE: appTitle,
    TG_PUBLIC_URL: baseUrl,
    TG_CSP: csp,
    TG_APPLE_ICON: appleIcon,
    TG_SOCIAL_IMAGE_URL: socialImageUrl,
    TG_TELEGRAM_API_ID: telegramApiId,
    TG_TELEGRAM_API_HASH: telegramApiHash,
    TG_VAPID_KEY: env.VAPID_KEY || '',
    TG_TEST_SESSION: env.TEST_SESSION || '',
  });

  return {
    base: './',
    envPrefix: ['VITE_', 'TG_'],
    assetsInclude: ['**/*.tgs'],
    define: {
      APP_VERSION: JSON.stringify(APP_VERSION),
      __FDB_APP_VERSION__: JSON.stringify(fdbAppVersion),
      __FDB_DEFAULT_SERVER_URL__: JSON.stringify(
        process.env.VITE_DEFAULT_SERVER_URL || env.VITE_DEFAULT_SERVER_URL || '',
      ),
      __FDB_DEFAULT_SERVER_URLS__: JSON.stringify(
        process.env.VITE_DEFAULT_SERVER_URLS || env.VITE_DEFAULT_SERVER_URLS || '',
      ),
    },
    resolve: {
      tsconfigPaths: true,
      // `lowlight` pins its own nested copy, while `@tiptap/extension-code-block-lowlight` uses the root one
      dedupe: ['highlight.js'],
    },
    css: {
      modules: {
        localsConvention: 'camelCase',
        generateScopedName: isProductionApp ? '[hash:base64:8]' : '[name]__[local]',
      },
    },
    server: {
      host: '0.0.0.0',
      port: 1234,
      strictPort: true,
      headers: responseHeaders,
      https: getHttpsConfig(httpsCertPath, httpsKeyPath),
      warmup: {
        clientFiles: DEV_BUNDLE_WARMUP_CLIENT_FILES,
      },
      watch: {
        ignored: DEV_SERVER_WATCH_IGNORES,
      },
    },
    preview: {
      headers: responseHeaders,
    },
    build: {
      sourcemap: true,
      cssTarget: browserslistToEsbuild(),
      assetsInlineLimit: (filePath) => (IMAGE_ASSET_RE.test(filePath) ? false : undefined),
    },
    worker: {
      plugins: () => [
        widgetSandbox.workerPlugin,
        ...(shouldCollectWorkerReportBundles ? [createWorkerBundleCollectorPlugin(workerReportBundles)] : []),
      ],
      rolldownOptions: {
        output: {
          entryFileNames: '[name]-[hash].js',
        },
      },
    },
    plugins,
  };
});

function createBundleReportPlugin(plugin: BundleReportPlugin, workerReportBundles: OutputBundle[]): Plugin {
  return {
    name: `${plugin.name}${BUNDLE_REPORT_PLUGIN_SUFFIX}`,
    async generateBundle(outputOptions, bundle, isWrite) {
      const generateBundle = parseBundleReportHook(plugin.generateBundle);

      await generateBundle?.call(
        this,
        outputOptions,
        mergeOutputBundles(bundle, workerReportBundles),
        isWrite,
      );
    },
  };
}

function createWorkerBundleCollectorPlugin(workerReportBundles: OutputBundle[]): Plugin {
  return {
    name: WORKER_BUNDLE_COLLECTOR_PLUGIN_NAME,
    generateBundle(_outputOptions, bundle) {
      workerReportBundles.push({ ...bundle });
    },
  };
}

function mergeOutputBundles(bundle: OutputBundle, workerReportBundles: OutputBundle[]): OutputBundle {
  const result: OutputBundle = {};

  Object.assign(result, bundle, ...workerReportBundles);

  return result;
}

function parseBundleReportHook(hook: unknown): BundleReportHook | undefined {
  if (typeof hook === 'function') {
    return hook as BundleReportHook;
  }

  if (!hook || typeof hook !== 'object' || !('handler' in hook) || typeof hook.handler !== 'function') {
    return undefined;
  }

  return hook.handler as BundleReportHook;
}

function setViteEnv(env: Record<string, string>) {
  Object.entries(env).forEach(([key, value]) => {
    process.env[key] = value;
  });
}

function buildCsp(appEnv: string) {
  return `
  default-src 'self';
  connect-src 'self' blob: data: http: https: ws: wss: ${appEnv === 'development' ? 'ipc:' : ''};
  script-src 'self' 'wasm-unsafe-eval';
  worker-src 'self' blob:;
  style-src 'self' 'unsafe-inline';
  font-src 'self' data:;
  img-src 'self' data: blob: http: https:;
  media-src 'self' blob: data: http: https:;
  object-src 'none';
  frame-src 'self' http: https:;
  base-uri 'none';
  form-action 'self';`
    .replace(/\s+/g, ' ').trim();
}

function buildProjectPath(projectPath: string) {
  return normalizePath(resolve(DIR_NAME, projectPath));
}

function isProjectFile(filePath: string, projectPath: string) {
  return normalizePath(filePath) === buildProjectPath(projectPath);
}

function isPathInsideProjectDirectory(filePath: string, projectPath: string) {
  return normalizePath(filePath).startsWith(`${buildProjectPath(projectPath)}/`);
}

function getHttpsConfig(httpsCertPath: string, httpsKeyPath: string) {
  if (!httpsCertPath || !httpsKeyPath) return undefined;

  return {
    cert: readFileSync(httpsCertPath),
    key: readFileSync(httpsKeyPath),
  };
}
