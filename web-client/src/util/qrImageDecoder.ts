import jsQR from 'jsqr';
import { getActions } from '../global';

import { RE_FDB_LINK } from '../config';
import { processDeepLink } from './deeplink';
import { openSystemFilesDialog } from './systemFilesDialog';

const INVALID_QR_TOAST = '未识别到有效的发电报二维码';
const RESERVED_ROOT_SEGMENTS = new Set([
  'api', 'assets', 'dl', 'downloads', 'get', 'admin', 'privacy', 'terms',
  'join', 'joinchat', 'contact', 'u', 'c', 's', 'a', 'addlist', 'addstickers',
  'addemoji', 'addtheme', 'login', 'auth', 'ws', 'media', 'oss-media',
]);
const BRANDED_HOST_REGEX = /^(?:www\.)?(?:aiwl2027\.com|fdb\.im|fadianbao\.im)$/i;
const VALID_USERNAME_REGEX = /^[A-Za-z][A-Za-z0-9_]{4,31}$/;

type NativeBarcodeDetector = {
  detect: (source: ImageBitmapSource) => Promise<Array<{ rawValue?: string }>>;
};

type BarcodeDetectorCtor = new (options?: { formats?: string[] }) => NativeBarcodeDetector;

async function decodeWithNativeBarcodeDetector(file: File): Promise<string | undefined> {
  const Ctor = (typeof window !== 'undefined'
    ? (window as unknown as { BarcodeDetector?: BarcodeDetectorCtor }).BarcodeDetector
    : undefined);
  if (!Ctor || typeof createImageBitmap !== 'function') {
    return undefined;
  }

  let bitmap: ImageBitmap | undefined;
  try {
    bitmap = await createImageBitmap(file);
    const detector = new Ctor({ formats: ['qr_code'] });
    const barcodes = await detector.detect(bitmap);
    for (const item of barcodes) {
      const value = String(item?.rawValue || '').trim();
      if (value) return value;
    }
  } catch {
    // Fall back to canvas + jsQR
  } finally {
    bitmap?.close();
  }
  return undefined;
}

async function loadImageSource(file: File): Promise<{
  source: CanvasImageSource;
  width: number;
  height: number;
  cleanup: () => void;
} | undefined> {
  if (typeof createImageBitmap === 'function') {
    try {
      const bitmap = await createImageBitmap(file);
      return {
        source: bitmap,
        width: bitmap.width,
        height: bitmap.height,
        cleanup: () => bitmap.close(),
      };
    } catch {
      // Fall back to HTMLImageElement
    }
  }

  return new Promise((resolve) => {
    const url = URL.createObjectURL(file);
    const img = new Image();
    img.onload = () => {
      resolve({
        source: img,
        width: img.naturalWidth || img.width,
        height: img.naturalHeight || img.height,
        cleanup: () => URL.revokeObjectURL(url),
      });
    };
    img.onerror = () => {
      URL.revokeObjectURL(url);
      resolve(undefined);
    };
    img.src = url;
  });
}

function tryJsQrOnImageData(imageData: ImageData): string | undefined {
  const direct = jsQR(imageData.data, imageData.width, imageData.height, {
    inversionAttempts: 'attemptBoth',
  });
  if (direct?.data?.trim()) {
    return direct.data.trim();
  }

  // High-contrast binarized grayscale pass for styled/gradient/dark QR cards
  const len = imageData.data.length;
  const enhanced = new Uint8ClampedArray(len);
  const inverted = new Uint8ClampedArray(len);
  let sumLum = 0;
  const pixelCount = len / 4;
  for (let i = 0; i < len; i += 4) {
    sumLum += 0.299 * imageData.data[i] + 0.587 * imageData.data[i + 1] + 0.114 * imageData.data[i + 2];
  }
  const threshold = Math.max(60, Math.min(200, Math.round(sumLum / Math.max(1, pixelCount))));
  for (let i = 0; i < len; i += 4) {
    const lum = 0.299 * imageData.data[i] + 0.587 * imageData.data[i + 1] + 0.114 * imageData.data[i + 2];
    const v = lum >= threshold ? 255 : 0;
    const inv = 255 - v;
    enhanced[i] = v;
    enhanced[i + 1] = v;
    enhanced[i + 2] = v;
    enhanced[i + 3] = 255;
    inverted[i] = inv;
    inverted[i + 1] = inv;
    inverted[i + 2] = inv;
    inverted[i + 3] = 255;
  }

  const enhancedHit = jsQR(enhanced, imageData.width, imageData.height, {
    inversionAttempts: 'dontInvert',
  });
  if (enhancedHit?.data?.trim()) {
    return enhancedHit.data.trim();
  }

  const invertedHit = jsQR(inverted, imageData.width, imageData.height, {
    inversionAttempts: 'dontInvert',
  });
  if (invertedHit?.data?.trim()) {
    return invertedHit.data.trim();
  }

  return undefined;
}

async function decodeWithCanvasJsQr(file: File): Promise<string | undefined> {
  const loaded = await loadImageSource(file);
  if (!loaded || loaded.width <= 0 || loaded.height <= 0) {
    return undefined;
  }

  const canvas = document.createElement('canvas');
  const ctx = canvas.getContext('2d', { willReadFrequently: true });
  if (!ctx) {
    loaded.cleanup();
    return undefined;
  }

  try {
    const maxDim = Math.max(loaded.width, loaded.height);
    const targetMaxDims = [maxDim, 1280, 800, 1800, 480];
    const triedDims = new Set<number>();

    for (const targetMax of targetMaxDims) {
      const clampedMax = Math.min(targetMax, 2400);
      const scale = clampedMax / maxDim;
      const w = Math.max(1, Math.round(loaded.width * scale));
      const h = Math.max(1, Math.round(loaded.height * scale));
      const key = w * 10000 + h;
      if (triedDims.has(key)) continue;
      triedDims.add(key);

      canvas.width = w;
      canvas.height = h;
      ctx.fillStyle = '#ffffff';
      ctx.fillRect(0, 0, w, h);
      ctx.drawImage(loaded.source, 0, 0, w, h);

      const imageData = ctx.getImageData(0, 0, w, h);
      const decoded = tryJsQrOnImageData(imageData);
      if (decoded) return decoded;
    }
  } catch {
    // Ignore decode errors
  } finally {
    loaded.cleanup();
  }

  return undefined;
}

/**
 * Decodes a QR code from a local image File purely client-side (zero external upload).
 * Prefers browser-native BarcodeDetector and falls back to multi-scale + contrast-enhanced jsQR.
 */
export async function decodeQrFromImageFile(file: File): Promise<string | undefined> {
  const nativeVal = await decodeWithNativeBarcodeDetector(file);
  if (nativeVal) return nativeVal;
  return decodeWithCanvasJsQr(file);
}

/**
 * Whitelist validator for FaDianBao QR deep links.
 * Accepts fdb:// links, https://aiwl2027.com/(u|contact|join|+|<username>), and same-origin hash routes.
 */
export function isValidFdbQrLink(raw: string): boolean {
  const trimmed = raw.trim();
  if (!trimmed) return false;

  if (RE_FDB_LINK.test(trimmed)) {
    try {
      const parsed = new URL(trimmed.replace(RE_FDB_LINK, 'https://fdb.local/'));
      const segs = parsed.pathname.split('/').filter(Boolean);
      const first = (segs[0] || '').toLowerCase();
      if (first === 'u' && segs[1]) return true;
      if (first === 'contact' && (segs[1] || parsed.searchParams.get('token'))) return true;
      if (first === 'join' && (segs[1] || parsed.searchParams.get('invite'))) return true;
      if (first === 'resolve' && (parsed.searchParams.get('domain') || parsed.searchParams.get('phone'))) return true;
      if (segs[0]?.startsWith('+') && segs[0].length > 1) return true;
    } catch {
      return false;
    }
    return false;
  }

  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== 'https:' && parsed.protocol !== 'http:') {
      return false;
    }
    const isBrandedHost = BRANDED_HOST_REGEX.test(parsed.hostname);
    const isSameOrigin = typeof window !== 'undefined' && parsed.hostname === window.location.hostname;

    if (isBrandedHost || isSameOrigin) {
      const hashMatch = parsed.hash.match(/^#\/?(join|contact|u)\/([^/\s?#]+)/i);
      if (hashMatch?.[2]) return true;

      const segs = parsed.pathname.split('/').filter(Boolean);
      const first = segs[0] || '';
      const lowerFirst = first.toLowerCase();
      if (lowerFirst === 'u' && segs[1]) return true;
      if (lowerFirst === 'contact' && segs[1]) return true;
      if (lowerFirst === 'join' && segs[1]) return true;
      if (first.startsWith('+') && first.length > 1) return true;
      if (
        isBrandedHost
        && segs.length === 1
        && !RESERVED_ROOT_SEGMENTS.has(lowerFirst)
        && VALID_USERNAME_REGEX.test(first)
      ) {
        return true;
      }
    }
  } catch {
    return false;
  }

  return false;
}

export async function scanLocalQrImageFile(
  file: File,
  options?: { onBeforeNavigate?: () => void },
): Promise<boolean> {
  const { showNotification } = getActions();
  const decoded = await decodeQrFromImageFile(file);
  if (!decoded || !isValidFdbQrLink(decoded)) {
    showNotification({ message: INVALID_QR_TOAST });
    return false;
  }

  options?.onBeforeNavigate?.();
  const handled = processDeepLink(decoded);
  if (!handled) {
    showNotification({ message: INVALID_QR_TOAST });
    return false;
  }
  return true;
}

export function openLocalQrImagePicker(options?: { onBeforeNavigate?: () => void }) {
  openSystemFilesDialog('image/*', (e) => {
    const input = e.target as HTMLInputElement;
    const file = input.files?.[0];
    if (!file) return;
    void scanLocalQrImageFile(file, options);
  }, true);
}
