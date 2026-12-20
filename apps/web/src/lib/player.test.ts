import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  attachStreamPlayer,
  parseRtcStats,
  type PlaybackTransport,
  type PlayerStats,
} from "./player";
import type { StreamStatus } from "../types/protocol";

const mockHlsInstances: Array<{
  config: Record<string, unknown>;
  loadSource: ReturnType<typeof vi.fn>;
  attachMedia: ReturnType<typeof vi.fn>;
  on: ReturnType<typeof vi.fn>;
  destroy: ReturnType<typeof vi.fn>;
}> = [];

vi.mock("hls.js", () => {
  class MockHls {
    static isSupported = vi.fn(() => true);
    static Events = {
      MANIFEST_PARSED: "hlsManifestParsed",
      ERROR: "hlsError",
    };
    config: Record<string, unknown>;
    loadSource = vi.fn();
    attachMedia = vi.fn();
    on = vi.fn();
    destroy = vi.fn();
    constructor(config: Record<string, unknown> = {}) {
      this.config = config;
      mockHlsInstances.push(this);
    }
  }
  return { default: MockHls };
});

class FakeRTCPeerConnection {
  static instances: FakeRTCPeerConnection[] = [];
  connectionState: RTCPconnectionStateLike = "new";
  iceGatheringState: RTCIceGatheringState = "complete";
  localDescription: { type: string; sdp: string } | null = null;
  remoteDescription: { type: string; sdp: string } | null = null;
  ontrack: ((ev: { streams: MediaStream[]; track: MediaStreamTrack }) => void) | null = null;
  onconnectionstatechange: (() => void) | null = null;
  closed = false;
  getStats = vi.fn(async () => new Map<string, Record<string, unknown>>());

  constructor() {
    FakeRTCPeerConnection.instances.push(this);
  }

  addTransceiver = vi.fn();
  createOffer = vi.fn(async () => ({ type: "offer", sdp: "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\n" }));
  setLocalDescription = vi.fn(async (desc: { type: string; sdp: string }) => {
    this.localDescription = desc;
  });
  setRemoteDescription = vi.fn(async (desc: { type: string; sdp: string }) => {
    this.remoteDescription = desc;
  });
  addEventListener = vi.fn();
  removeEventListener = vi.fn();
  close = vi.fn(() => {
    this.closed = true;
  });

  emitState(state: RTCPconnectionStateLike) {
    this.connectionState = state;
    this.onconnectionstatechange?.();
  }
}

type RTCPconnectionStateLike = "new" | "connecting" | "connected" | "disconnected" | "failed" | "closed";

function createVideoMock(): HTMLVideoElement {
  const video = document.createElement("video");
  video.play = vi.fn(() => Promise.resolve());
  video.load = vi.fn();
  video.canPlayType = vi.fn((): CanPlayTypeResult => "");
  return video;
}

describe("parseRtcStats", () => {
  it("computes bitrate, fps, resolution, RTT, and packet loss across samples", () => {
    const firstReport = new Map<string, Record<string, unknown>>([
      [
        "v1",
        {
          type: "inbound-rtp",
          kind: "video",
          bytesReceived: 100_000,
          timestamp: 1000,
          framesPerSecond: 15.04,
          frameWidth: 1920,
          frameHeight: 1080,
          packetsReceived: 100,
          packetsLost: 0,
        },
      ],
      [
        "cp1",
        {
          type: "candidate-pair",
          state: "succeeded",
          nominated: true,
          currentRoundTripTime: 0.032,
        },
      ],
    ]);

    const r1 = parseRtcStats(firstReport);
    expect(r1.stats).toEqual({
      bitrateKbps: null,
      fps: 15,
      width: 1920,
      height: 1080,
      rttMs: 32,
      packetLossPct: 0,
    });
    expect(r1.sample).toBeDefined();

    const secondReport = new Map<string, Record<string, unknown>>([
      [
        "v1",
        {
          type: "inbound-rtp",
          kind: "video",
          bytesReceived: 350_000, // +250 KB in 1s = 2000 kbps
          timestamp: 2000,
          framesPerSecond: 14.96,
          frameWidth: 1920,
          frameHeight: 1080,
          packetsReceived: 198,
          packetsLost: 2,
        },
      ],
      [
        "cp1",
        {
          type: "candidate-pair",
          state: "succeeded",
          currentRoundTripTime: 0.025,
        },
      ],
    ]);

    const r2 = parseRtcStats(secondReport, r1.sample);
    expect(r2.stats).toEqual({
      bitrateKbps: 2000,
      fps: 15,
      width: 1920,
      height: 1080,
      rttMs: 25,
      packetLossPct: 2,
    });
  });

  it("prefers transport.selectedCandidatePairId, then selected/nominated, over plain succeeded pairs", () => {
    const withTransport = new Map<string, Record<string, unknown>>([
      [
        "cp-stale",
        {
          id: "cp-stale",
          type: "candidate-pair",
          state: "succeeded",
          nominated: true,
          currentRoundTripTime: 0.145,
        },
      ],
      [
        "t1",
        {
          type: "transport",
          selectedCandidatePairId: "cp-active",
        },
      ],
      [
        "cp-active",
        {
          id: "cp-active",
          type: "candidate-pair",
          state: "succeeded",
          currentRoundTripTime: 0.018,
        },
      ],
    ]);
    expect(parseRtcStats(withTransport).stats.rttMs).toBe(18);

    const withoutTransport = new Map<string, Record<string, unknown>>([
      [
        "cp-succeeded",
        {
          type: "candidate-pair",
          state: "succeeded",
          currentRoundTripTime: 0.12,
        },
      ],
      [
        "cp-nominated",
        {
          type: "candidate-pair",
          state: "succeeded",
          nominated: true,
          currentRoundTripTime: 0.044,
        },
      ],
      [
        "cp-selected",
        {
          type: "candidate-pair",
          state: "succeeded",
          selected: true,
          currentRoundTripTime: 0.021,
        },
      ],
    ]);
    expect(parseRtcStats(withoutTransport).stats.rttMs).toBe(21);
  });
});

describe("attachStreamPlayer", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    FakeRTCPeerConnection.instances = [];
    mockHlsInstances.length = 0;
    vi.stubGlobal("RTCPeerConnection", FakeRTCPeerConnection);
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("retries WHEP with bounded backoff while stream_status is starting and stays on WebRTC", async () => {
    let status: StreamStatus = "starting";
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response("not ready", { status: 404 }))
      .mockResolvedValueOnce(
        new Response("v=0\r\n", {
          status: 201,
          headers: { Location: "/whep/cam_a1/session-1" },
        }),
      );
    vi.stubGlobal("fetch", fetchMock);

    const transports: PlaybackTransport[] = [];
    const video = createVideoMock();
    const handle = attachStreamPlayer(video, {
      whepUrl: "/whep/cam_a1/whep",
      hlsUrl: "/hls/cam_a1/index.m3u8?token=tok1",
      token: "tok1",
      getStreamStatus: () => status,
      onTransport: (t) => transports.push(t),
      whepRetryDelayMs: 200,
    });

    // First WHEP attempt hits 404 while starting -> schedules retry, no LL-HLS fallback.
    await vi.advanceTimersByTimeAsync(0);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(transports).not.toContain("ll-hls");

    // Advance past retry delay -> second attempt succeeds.
    status = "live";
    await vi.advanceTimersByTimeAsync(250);
    expect(fetchMock).toHaveBeenCalledTimes(2);

    const pc = FakeRTCPeerConnection.instances.at(-1)!;
    pc.emitState("connected");
    expect(transports.at(-1)).toBe("webrtc");
    expect(mockHlsInstances).toHaveLength(0);

    // Update credentials and verify stop() sends DELETE with refreshed bearer token.
    handle.updateCredentials({ token: "tok2", hlsUrl: "/hls/cam_a1/index.m3u8?token=tok2" });
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 200 }));
    handle.stop();
    expect(fetchMock).toHaveBeenLastCalledWith(
      "/whep/cam_a1/session-1",
      expect.objectContaining({
        method: "DELETE",
        headers: { Authorization: "Bearer tok2" },
      }),
    );
  });

  it("retries WHEP on 404/503 during idle and early live cold wake before falling back to LL-HLS", async () => {
    let status: StreamStatus = "idle";
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response("cold", { status: 404 }))
      .mockResolvedValueOnce(new Response("warming", { status: 503 }))
      .mockResolvedValueOnce(
        new Response("v=0\r\n", {
          status: 201,
          headers: { Location: "/whep/cam_a1/session-cold" },
        }),
      );
    vi.stubGlobal("fetch", fetchMock);

    const transports: PlaybackTransport[] = [];
    const video = createVideoMock();
    const handle = attachStreamPlayer(video, {
      whepUrl: "/whep/cam_a1/whep",
      hlsUrl: "/hls/cam_a1/index.m3u8?token=tok1",
      token: "tok1",
      getStreamStatus: () => status,
      onTransport: (t) => transports.push(t),
      whepRetryDelayMs: 100,
    });

    await vi.advanceTimersByTimeAsync(0);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(transports).not.toContain("ll-hls");

    // Edge transitions to live early while MediaMTX is still warming up -> retries once more
    status = "live";
    await vi.advanceTimersByTimeAsync(150);
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(transports).not.toContain("ll-hls");

    await vi.advanceTimersByTimeAsync(250);
    expect(fetchMock).toHaveBeenCalledTimes(3);
    FakeRTCPeerConnection.instances.at(-1)!.emitState("connected");
    expect(transports.at(-1)).toBe("webrtc");

    fetchMock.mockResolvedValueOnce(new Response(null, { status: 200 }));
    handle.stop();
  });

  it("aborts hung WHEP POST on timeout and on stop()", async () => {
    const signals: AbortSignal[] = [];
    const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
      if (init?.signal) signals.push(init.signal);
      return new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener("abort", () => {
          reject(new DOMException("Aborted", "AbortError"));
        });
      });
    });
    vi.stubGlobal("fetch", fetchMock);

    const transports: PlaybackTransport[] = [];
    const video = createVideoMock();
    const handle = attachStreamPlayer(video, {
      whepUrl: "/whep/cam_a1/whep",
      hlsUrl: "/hls/cam_a1/index.m3u8?token=tok1",
      token: "tok1",
      onTransport: (t) => transports.push(t),
      whepRequestTimeoutMs: 500,
    });

    await vi.advanceTimersByTimeAsync(0);
    expect(signals).toHaveLength(1);
    expect(signals[0]!.aborted).toBe(false);

    // Timeout aborts the hung WHEP POST and falls back to LL-HLS
    await vi.advanceTimersByTimeAsync(550);
    expect(signals[0]!.aborted).toBe(true);
    expect(transports.at(-1)).toBe("ll-hls");
    handle.stop();

    // Also verify immediate abort when stop() is called before timeout
    signals.length = 0;
    const handle2 = attachStreamPlayer(createVideoMock(), {
      whepUrl: "/whep/cam_a1/whep",
      hlsUrl: "/hls/cam_a1/index.m3u8?token=tok1",
      token: "tok1",
      onTransport: () => {},
      whepRequestTimeoutMs: 8000,
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(signals).toHaveLength(1);
    expect(signals[0]!.aborted).toBe(false);
    handle2.stop();
    expect(signals[0]!.aborted).toBe(true);
  });

  it("issues DELETE immediately for late WHEP Location received after stop()", async () => {
    let resolveWhep!: (res: Response) => void;
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (init?.method === "POST") {
        return new Promise<Response>((resolve) => {
          resolveWhep = resolve;
        });
      }
      return Promise.resolve(new Response(null, { status: 200 }));
    });
    vi.stubGlobal("fetch", fetchMock);

    const handle = attachStreamPlayer(createVideoMock(), {
      whepUrl: "/whep/cam_a1/whep",
      hlsUrl: "/hls/cam_a1/index.m3u8?token=tok1",
      token: "tok-late",
      onTransport: () => {},
    });

    await vi.advanceTimersByTimeAsync(0);
    // Stop player while WHEP POST is still in flight
    handle.stop();

    // Server responds late with a created WHEP session Location -> player must DELETE it immediately
    resolveWhep(
      new Response("v=0\r\n", {
        status: 201,
        headers: { Location: "/whep/cam_a1/orphan-session" },
      }),
    );
    await vi.advanceTimersByTimeAsync(0);

    expect(fetchMock).toHaveBeenCalledWith(
      "/whep/cam_a1/orphan-session",
      expect.objectContaining({
        method: "DELETE",
        headers: { Authorization: "Bearer tok-late" },
      }),
    );
  });

  it("tolerates transient ICE disconnected within grace period and falls back to LL-HLS if prolonged", async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      new Response("v=0\r\n", {
        status: 201,
        headers: { Location: "/whep/cam_a1/session-2" },
      }),
    );
    vi.stubGlobal("fetch", fetchMock);

    const transports: PlaybackTransport[] = [];
    const statsUpdates: Array<PlayerStats | null> = [];
    const video = createVideoMock();

    const handle = attachStreamPlayer(video, {
      whepUrl: "/whep/cam_a1/whep",
      hlsUrl: "/hls/cam_a1/index.m3u8?token=tok1",
      token: "tok1",
      onTransport: (t) => transports.push(t),
      onStats: (s) => statsUpdates.push(s),
      disconnectGraceMs: 3000,
      statsIntervalMs: 1000,
    });

    await vi.advanceTimersByTimeAsync(0);
    const pc = FakeRTCPeerConnection.instances[0]!;
    pc.getStats.mockResolvedValue(
      new Map<string, Record<string, unknown>>([
        [
          "v1",
          {
            type: "inbound-rtp",
            kind: "video",
            bytesReceived: 50_000,
            timestamp: 1000,
            framesPerSecond: 15,
            frameWidth: 1280,
            frameHeight: 720,
            packetsReceived: 50,
            packetsLost: 0,
          },
        ],
      ]),
    );

    pc.emitState("connected");
    await vi.advanceTimersByTimeAsync(0);
    expect(transports.at(-1)).toBe("webrtc");
    expect(statsUpdates.some((s) => s?.width === 1280 && s?.height === 720)).toBe(true);

    // Transient disconnect for 1.5s then reconnect -> stays on WebRTC!
    pc.emitState("disconnected");
    await vi.advanceTimersByTimeAsync(1500);
    expect(transports).not.toContain("ll-hls");
    pc.emitState("connected");
    await vi.advanceTimersByTimeAsync(2500);
    expect(transports).not.toContain("ll-hls");

    // Prolonged disconnect past 3s grace -> falls back to LL-HLS with refreshed token in xhrSetup.
    handle.updateCredentials({ token: "tok-refreshed", hlsUrl: "/hls/cam_a1/index.m3u8?token=tok-refreshed" });
    pc.emitState("disconnected");
    await vi.advanceTimersByTimeAsync(3100);
    expect(transports.at(-1)).toBe("ll-hls");
    expect(statsUpdates.at(-1)).toBeNull();
    expect(mockHlsInstances).toHaveLength(1);
    expect(mockHlsInstances[0]!.loadSource).toHaveBeenCalledWith("/hls/cam_a1/index.m3u8?token=tok-refreshed");

    const xhrSetup = mockHlsInstances[0]!.config.xhrSetup as (xhr: { setRequestHeader: (k: string, v: string) => void }) => void;
    const setRequestHeader = vi.fn();
    xhrSetup({ setRequestHeader });
    expect(setRequestHeader).toHaveBeenCalledWith("Authorization", "Bearer tok-refreshed");

    handle.stop();
    expect(mockHlsInstances[0]!.destroy).toHaveBeenCalledTimes(1);
  });

  it("falls back immediately to LL-HLS on non-retryable WHEP error and cleans up on stop", async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response("unauthorized", { status: 401 }));
    vi.stubGlobal("fetch", fetchMock);

    const transports: PlaybackTransport[] = [];
    const video = createVideoMock();
    const handle = attachStreamPlayer(video, {
      whepUrl: "/whep/cam_a1/whep",
      hlsUrl: "/hls/cam_a1/index.m3u8?token=tok1",
      token: "tok1",
      getStreamStatus: () => "starting",
      onTransport: (t) => transports.push(t),
    });

    await vi.advanceTimersByTimeAsync(0);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(transports.at(-1)).toBe("ll-hls");
    expect(mockHlsInstances).toHaveLength(1);

    handle.stop();
    expect(mockHlsInstances[0]!.destroy).toHaveBeenCalledTimes(1);
  });

  it("recovers Safari native LL-HLS once on refreshed token URL and reports fatal playback error otherwise", async () => {
    // Force immediate LL-HLS fallback with Safari native HLS support
    const fetchMock = vi.fn().mockResolvedValue(new Response("unavailable", { status: 401 }));
    vi.stubGlobal("fetch", fetchMock);

    const events: Array<{ transport: PlaybackTransport; detail?: string }> = [];
    const video = createVideoMock();
    video.canPlayType = vi.fn((type: string): CanPlayTypeResult =>
      type === "application/vnd.apple.mpegurl" ? "maybe" : "",
    );

    const handle = attachStreamPlayer(video, {
      whepUrl: "/whep/cam_a1/whep",
      hlsUrl: "/hls/cam_a1/index.m3u8?token=tok1",
      token: "tok1",
      onTransport: (transport, detail) => events.push({ transport, detail }),
    });

    await vi.advanceTimersByTimeAsync(0);
    expect(events.at(-1)).toEqual({ transport: "ll-hls", detail: undefined });
    expect(mockHlsInstances).toHaveLength(0);
    expect(video.getAttribute("src")).toBe("/hls/cam_a1/index.m3u8?token=tok1");
    // jsdom resolves video.src to an absolute URL, which previously broke video.src !== currentHlsUrl
    expect(video.src).not.toBe("/hls/cam_a1/index.m3u8?token=tok1");
    expect(video.play).toHaveBeenCalledTimes(1);

    // Refresh credentials with a new HLS token URL -> next video error should reload once
    handle.updateCredentials({
      token: "tok2",
      hlsUrl: "/hls/cam_a1/index.m3u8?token=tok2",
    });
    video.dispatchEvent(new Event("error"));
    expect(video.getAttribute("src")).toBe("/hls/cam_a1/index.m3u8?token=tok2");
    expect(video.play).toHaveBeenCalledTimes(2);
    expect(events.some((e) => e.transport === "error")).toBe(false);

    // Another error without a newer URL must surface fatal playback error instead of looping
    video.dispatchEvent(new Event("error"));
    expect(events.at(-1)).toEqual({
      transport: "error",
      detail: "LL-HLS playback error",
    });
    expect(video.play).toHaveBeenCalledTimes(2);

    handle.stop();
  });

  it("reports Safari native LL-HLS fatal error immediately when URL has not changed", async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response("unavailable", { status: 401 }));
    vi.stubGlobal("fetch", fetchMock);

    const events: Array<{ transport: PlaybackTransport; detail?: string }> = [];
    const video = createVideoMock();
    video.canPlayType = vi.fn((type: string): CanPlayTypeResult =>
      type === "application/vnd.apple.mpegurl" ? "probably" : "",
    );

    const handle = attachStreamPlayer(video, {
      whepUrl: "/whep/cam_a1/whep",
      hlsUrl: "/hls/cam_a1/index.m3u8?token=tok1",
      token: "tok1",
      onTransport: (transport, detail) => events.push({ transport, detail }),
    });

    await vi.advanceTimersByTimeAsync(0);
    expect(events.at(-1)).toEqual({ transport: "ll-hls", detail: undefined });
    expect(video.play).toHaveBeenCalledTimes(1);

    // Error with unchanged relative URL must NOT reload video.src and must report fatal error
    video.dispatchEvent(new Event("error"));
    expect(video.play).toHaveBeenCalledTimes(1);
    expect(events.at(-1)).toEqual({
      transport: "error",
      detail: "LL-HLS playback error",
    });

    handle.stop();
    expect(video.getAttribute("src")).toBeNull();
    expect(video.load).toHaveBeenCalledTimes(1);
  });

  it("clears stale video.srcObject on WebRTC-to-LL-HLS fallback after ontrack", async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      new Response("v=0\r\n", {
        status: 201,
        headers: { Location: "/whep/cam_a1/session-ontrack" },
      }),
    );
    vi.stubGlobal("fetch", fetchMock);

    const transports: PlaybackTransport[] = [];
    const video = createVideoMock();
    const handle = attachStreamPlayer(video, {
      whepUrl: "/whep/cam_a1/whep",
      hlsUrl: "/hls/cam_a1/index.m3u8?token=tok1",
      token: "tok1",
      onTransport: (t) => transports.push(t),
    });

    await vi.advanceTimersByTimeAsync(0);
    const pc = FakeRTCPeerConnection.instances[0]!;

    // Simulate WebRTC media track arrival attaching a MediaStream to video.srcObject
    const fakeStream = { id: "webrtc-stream-1" } as unknown as MediaStream;
    pc.ontrack?.({ streams: [fakeStream], track: {} as MediaStreamTrack });
    expect(video.srcObject).toBe(fakeStream);

    // WebRTC connection fails -> must clear video.srcObject before falling back to LL-HLS
    pc.emitState("failed");
    await vi.advanceTimersByTimeAsync(0);

    expect(transports.at(-1)).toBe("ll-hls");
    expect(video.srcObject).toBeNull();
    expect(mockHlsInstances).toHaveLength(1);
    expect(mockHlsInstances[0]!.attachMedia).toHaveBeenCalledWith(video);

    handle.stop();
  });
});
