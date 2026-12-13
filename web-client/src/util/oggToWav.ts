import decoderWorkerUrl from 'opus-recorder/dist/decoderWorker.min.js?url';
import waveWorkerUrl from 'opus-recorder/dist/waveWorker.min.js?url';

const SAMPLE_RATE = 48000;
const BIT_DEPTH = 16;
const OGG_TO_WAV_TIMEOUT_MS = 15_000;

export async function oggToWav(opusData: Blob): Promise<Blob> {
  const arrayBuffer = await new Response(opusData).arrayBuffer();

  return new Promise((resolve, reject) => {
    const typedArray = new Uint8Array(arrayBuffer);

    let decoderWorker: Worker | undefined = new Worker(decoderWorkerUrl);
    let wavWorker: Worker | undefined = new Worker(waveWorkerUrl);
    let settled = false;

    const cleanup = () => {
      if (timeoutId !== undefined) {
        clearTimeout(timeoutId);
        timeoutId = undefined;
      }
      if (decoderWorker) {
        try { decoderWorker.terminate(); } catch { /* ignore */ }
        decoderWorker = undefined;
      }
      if (wavWorker) {
        try { wavWorker.terminate(); } catch { /* ignore */ }
        wavWorker = undefined;
      }
    };

    const fail = (err: Error) => {
      if (settled) return;
      settled = true;
      cleanup();
      reject(err);
    };

    let timeoutId: ReturnType<typeof setTimeout> | undefined = setTimeout(() => {
      fail(new Error('OGG_TO_WAV_TIMEOUT'));
    }, OGG_TO_WAV_TIMEOUT_MS);

    decoderWorker.onerror = (ev) => {
      fail(new Error(ev?.message || 'OGG_DECODER_WORKER_ERROR'));
    };

    wavWorker.onerror = (ev) => {
      fail(new Error(ev?.message || 'WAV_ENCODER_WORKER_ERROR'));
    };

    decoderWorker.onmessage = (e) => {
      if (settled || !wavWorker) return;
      // eslint-disable-next-line no-null/no-null
      if (e.data === null) {
        // `null` means decoder is finished
        wavWorker.postMessage({ command: 'done' });
      } else {
        // `e.data` contains decoded buffers as float32 values
        wavWorker.postMessage(
          {
            command: 'encode',
            buffers: e.data,
          },
          e.data.map(({ buffer }: Float32Array) => buffer),
        );
      }
    };

    wavWorker.onmessage = (e) => {
      if (settled) return;
      if (e.data?.message === 'page') {
        settled = true;
        const wavBlob = new Blob([e.data.page], { type: 'audio/wav' });
        cleanup();
        resolve(wavBlob);
      }
    };

    try {
      wavWorker.postMessage({
        command: 'init',
        wavBitDepth: BIT_DEPTH,
        wavSampleRate: SAMPLE_RATE,
      });

      decoderWorker.postMessage({
        command: 'init',
        decoderSampleRate: SAMPLE_RATE,
        outputBufferSampleRate: SAMPLE_RATE,
      });

      decoderWorker.postMessage({
        command: 'decode',
        pages: typedArray,
      }, [typedArray.buffer]);
    } catch (err) {
      fail(err instanceof Error ? err : new Error('OGG_TO_WAV_POST_ERROR'));
    }
  });
}
