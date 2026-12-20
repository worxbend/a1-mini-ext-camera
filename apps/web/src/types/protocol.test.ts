import { describe, expect, it } from "vitest";
import {
  ALERT_RULE_THRESHOLD_BOUNDS,
  alertRuleThresholdBounds,
  controlsDisplayRotationDeg,
  displayRotationDeg,
  hardwareRotationDeg,
  parseMediaMeta,
  type AlertRuleKey,
  type MediaMeta,
} from "./protocol";

describe("rotation split helpers", () => {
  it("maps CameraControls rotation_deg to ISP hardwareRotationDeg (0 or 180 only)", () => {
    expect(hardwareRotationDeg(0)).toBe(0);
    expect(hardwareRotationDeg(90)).toBe(0);
    expect(hardwareRotationDeg(180)).toBe(180);
    expect(hardwareRotationDeg(270)).toBe(0);
  });

  it("maps CameraControls rotation_deg to controlsDisplayRotationDeg (0, 90, or 270 only)", () => {
    expect(controlsDisplayRotationDeg(0)).toBe(0);
    expect(controlsDisplayRotationDeg(90)).toBe(90);
    expect(controlsDisplayRotationDeg(180)).toBe(0);
    expect(controlsDisplayRotationDeg(270)).toBe(270);
  });
});

describe("parseMediaMeta", () => {
  it("returns empty object for empty, malformed, primitive, or array JSON", () => {
    expect(parseMediaMeta()).toEqual({});
    expect(parseMediaMeta("")).toEqual({});
    expect(parseMediaMeta("{bad json")).toEqual({});
    expect(parseMediaMeta("null")).toEqual({});
    expect(parseMediaMeta("123")).toEqual({});
    expect(parseMediaMeta('"hello"')).toEqual({});
    expect(parseMediaMeta("[]")).toEqual({});
    expect(parseMediaMeta('[90, 24]')).toEqual({});
  });

  it("accepts valid 0/90/270 display_rotation_deg and non-negative integer frames/fps", () => {
    expect(parseMediaMeta(JSON.stringify({ display_rotation_deg: 0, frames: 0, fps: 0 }))).toEqual({
      display_rotation_deg: 0,
      frames: 0,
      fps: 0,
    });
    expect(parseMediaMeta(JSON.stringify({ display_rotation_deg: 90, frames: 120, fps: 24 }))).toEqual({
      display_rotation_deg: 90,
      frames: 120,
      fps: 24,
    });
    expect(parseMediaMeta(JSON.stringify({ display_rotation_deg: 270, frames: 42, fps: 30 }))).toEqual({
      display_rotation_deg: 270,
      frames: 42,
      fps: 30,
    });
  });

  it("ignores invalid display_rotation_deg (including 180) and non-integer or negative frames/fps", () => {
    expect(
      parseMediaMeta(
        JSON.stringify({
          display_rotation_deg: 180,
          frames: -5,
          fps: 24.5,
        }),
      ),
    ).toEqual({});

    expect(
      parseMediaMeta(
        JSON.stringify({
          display_rotation_deg: 45,
          frames: 10.2,
          fps: -1,
        }),
      ),
    ).toEqual({});

    expect(
      parseMediaMeta(
        JSON.stringify({
          display_rotation_deg: "90",
          frames: "100",
          fps: null,
        }),
      ),
    ).toEqual({});
  });
});

describe("displayRotationDeg", () => {
  it("extracts 90 and 270 from JSON strings, MediaMeta objects, and media items, ignoring 180", () => {
    expect(displayRotationDeg(null)).toBe(0);
    expect(displayRotationDeg(undefined)).toBe(0);
    expect(displayRotationDeg("")).toBe(0);
    expect(displayRotationDeg(JSON.stringify({ display_rotation_deg: 90 }))).toBe(90);
    expect(displayRotationDeg(JSON.stringify({ display_rotation_deg: 270 }))).toBe(270);
    expect(displayRotationDeg(JSON.stringify({ display_rotation_deg: 180 }))).toBe(0);
    expect(displayRotationDeg({ meta_json: JSON.stringify({ display_rotation_deg: 270 }) })).toBe(270);
    expect(displayRotationDeg({ meta_json: JSON.stringify({ display_rotation_deg: 180 }) })).toBe(0);
    expect(displayRotationDeg({ display_rotation_deg: 90 })).toBe(90);
    expect(displayRotationDeg({ display_rotation_deg: 180 as unknown as MediaMeta["display_rotation_deg"] })).toBe(0);
  });
});

describe("alertRuleThresholdBounds", () => {
  it("matches pkg/protocol/api.go bounds for threshold rules and returns undefined for non-threshold rules", () => {
    expect(ALERT_RULE_THRESHOLD_BOUNDS).toEqual({
      quota_warn: { min: 1, max: 100 },
      pi_overheat: { min: 40, max: 100 },
    });
    expect(alertRuleThresholdBounds("quota_warn")).toEqual({ min: 1, max: 100 });
    expect(alertRuleThresholdBounds("pi_overheat")).toEqual({ min: 40, max: 100 });

    const nonThresholdRules: AlertRuleKey[] = [
      "print_started",
      "print_finished",
      "print_failed",
      "pi_throttled",
      "camera_online",
      "camera_offline",
    ];
    for (const key of nonThresholdRules) {
      expect(alertRuleThresholdBounds(key)).toBeUndefined();
    }
    expect(alertRuleThresholdBounds("toString" as AlertRuleKey)).toBeUndefined();
  });
});
