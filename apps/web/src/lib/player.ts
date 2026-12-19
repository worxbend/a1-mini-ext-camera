import type HlsType from "hls.js";

export type PlaybackTransport = "connecting" | "webrtc" | "ll-hls" | "error";

export interface StreamPlayerHandle {
  stop: () => void;
}

/**
 * Connects a <video> element to MediaMTX using WebRTC (WHEP) first, automatically falling
 * back to LL-HLS (dynamically importing hls.js only on fallback, or using native Safari HLS)
 * if WebRTC ICE or signaling fails within 5s.
 */
export function attachStreamPlayer(
  video: HTMLVideoElement,
  opts: {
    whepUrl: string;
    hlsUrl: string;
    token: string;
    onTransport: (t: PlaybackTransport, detail?: string) => void;
  },
): StreamPlayerHandle {
  let stopped = false;
  let pc: RTCPeerConnection | null = null;
  let hls: HlsType | null = null;
  let sessionUrl: string | null = null;
  let fallbackTimer: number | null = null;

  const cleanupWebRTC = () => {
    if (fallbackTimer !== null) {
      window.clearTimeout(fallbackTimer);
      fallbackTimer = null;
    }
    if (pc) {
      pc.ontrack = null;
      pc.onconnectionstatechange = null;
      pc.close();
      pc = null;
    }
    if (sessionUrl) {
      const target = sessionUrl;
      sessionUrl = null;
      fetch(target, {
        method: "DELETE",
        headers: { Authorization: `Bearer ${opts.token}` },
      }).catch(() => {});
    }
  };

  const cleanupHLS = () => {
    if (hls) {
      hls.destroy();
      hls = null;
    }
  };

  const startLLHLS = async () => {
    if (stopped) return;
    cleanupWebRTC();
    cleanupHLS();
    opts.onTransport("ll-hls");

    if (video.canPlayType("application/vnd.apple.mpegurl")) {
      video.src = opts.hlsUrl;
      video.play().catch(() => {});
      return;
    }

    try {
      const { default: Hls } = await import("hls.js");
      if (stopped) return;
      if (!Hls.isSupported()) {
        opts.onTransport("error", "Browser supports neither WebRTC nor HLS");
        return;
      }
      hls = new Hls({
        lowLatencyMode: true,
        liveSyncDurationCount: 2,
        backBufferLength: 10,
      });
      hls.loadSource(opts.hlsUrl);
      hls.attachMedia(video);
      hls.on(Hls.Events.MANIFEST_PARSED, () => {
        video.play().catch(() => {});
      });
      hls.on(Hls.Events.ERROR, (_ev, data) => {
        if (data.fatal) {
          opts.onTransport("error", `LL-HLS error: ${data.details}`);
        }
      });
    } catch (err) {
      opts.onTransport("error", err instanceof Error ? err.message : "Failed to load LL-HLS player");
    }
  };

  const startWebRTC = async () => {
    if (stopped) return;
    if (typeof RTCPeerConnection === "undefined") {
      void startLLHLS();
      return;
    }

    opts.onTransport("connecting");
    try {
      pc = new RTCPeerConnection({
        iceServers: [{ urls: "stun:stun.l.google.com:19302" }],
      });
      pc.addTransceiver("video", { direction: "recvonly" });

      pc.ontrack = (ev) => {
        if (stopped) return;
        const stream = ev.streams[0] ?? new MediaStream([ev.track]);
        video.srcObject = stream;
        video.play().catch(() => {});
      };

      pc.onconnectionstatechange = () => {
        if (!pc || stopped) return;
        if (pc.connectionState === "connected") {
          if (fallbackTimer !== null) {
            window.clearTimeout(fallbackTimer);
            fallbackTimer = null;
          }
          opts.onTransport("webrtc");
        } else if (pc.connectionState === "failed" || pc.connectionState === "disconnected") {
          void startLLHLS();
        }
      };

      const offer = await pc.createOffer();
      await pc.setLocalDescription(offer);

      await waitIceGathering(pc, 1200);
      if (stopped || !pc.localDescription) return;

      fallbackTimer = window.setTimeout(() => {
        if (!stopped && pc && pc.connectionState !== "connected") {
          void startLLHLS();
        }
      }, 5000);

      const res = await fetch(opts.whepUrl, {
        method: "POST",
        headers: {
          "Content-Type": "application/sdp",
          Authorization: `Bearer ${opts.token}`,
        },
        body: pc.localDescription.sdp,
      });
      if (!res.ok) {
        throw new Error(`WHEP HTTP ${res.status}`);
      }
      sessionUrl = res.headers.get("Location");
      const answerSdp = await res.text();
      if (stopped || !pc) return;
      await pc.setRemoteDescription({ type: "answer", sdp: answerSdp });
    } catch {
      void startLLHLS();
    }
  };

  void startWebRTC();

  return {
    stop: () => {
      stopped = true;
      cleanupWebRTC();
      cleanupHLS();
      video.srcObject = null;
      video.removeAttribute("src");
    },
  };
}

function waitIceGathering(pc: RTCPeerConnection, timeoutMs: number): Promise<void> {
  if (pc.iceGatheringState === "complete") {
    return Promise.resolve();
  }
  return new Promise((resolve) => {
    const done = () => {
      pc.removeEventListener("icegatheringstatechange", onState);
      window.clearTimeout(timer);
      resolve();
    };
    const onState = () => {
      if (pc.iceGatheringState === "complete") done();
    };
    const timer = window.setTimeout(done, timeoutMs);
    pc.addEventListener("icegatheringstatechange", onState);
  });
}
