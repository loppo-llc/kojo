import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { CloudBackupSection } from "./CloudBackupSection";
import { api, type CloudBackupStatus } from "../../lib/api";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const sampleStatus: CloudBackupStatus = {
  enabled: true,
  repo: "s3:https://s3.example.com/loppo-kojo-backup/restic",
  s3Region: "ap-northeast-1",
  dailyHourLocal: 4,
  includeProviderTranscripts: true,
  keepDaily: 14,
  keepWeekly: 8,
  keepMonthly: 12,
  s3AccessKeyId: "********",
  s3SecretAccessKey: "********",
  resticPassword: "********",
  s3AccessKeyIdConfigured: true,
  s3SecretAccessKeyConfigured: true,
  resticPasswordConfigured: true,
  running: false,
  lastSuccessAt: "2026-12-06T04:15:00Z",
  lastSnapshotId: "abcdef1234567890",
  bytesAdded: 15 * 1024 * 1024,
  resticAvailable: true,
  resticPath: "/opt/homebrew/bin/restic",
};

describe("CloudBackupSection", () => {
  it("loads status, renders snapshot metrics, and saves without overwriting unchanged secrets", async () => {
    vi.spyOn(api.system.cloudBackup, "get").mockResolvedValue(sampleStatus);
    const updateSpy = vi.spyOn(api.system.cloudBackup, "update").mockResolvedValue({
      ...sampleStatus,
      dailyHourLocal: 5,
    });
    const flashSuccess = vi.fn();
    const setError = vi.fn();

    render(<CloudBackupSection setError={setError} flashSuccess={flashSuccess} />);

    await waitFor(() => {
      expect((screen.getByLabelText(/restic リポジトリ|Restic repository/i) as HTMLInputElement).value).toBe(
        sampleStatus.repo,
      );
      expect((screen.getByLabelText(/S3 リージョン|S3 Region/i) as HTMLInputElement).value).toBe(
        "ap-northeast-1",
      );
    });
    expect(screen.getByText("abcdef123456")).toBeTruthy();
    expect(screen.getByText("15.0 MB")).toBeTruthy();

    fireEvent.change(screen.getByLabelText(/S3 リージョン|S3 Region/i), {
      target: { value: "auto" },
    });
    fireEvent.change(screen.getByLabelText(/毎日実行時刻|Daily schedule/i), {
      target: { value: "5" },
    });
    fireEvent.click(screen.getByRole("button", { name: /設定を保存|Save Settings/i }));

    await waitFor(() => expect(updateSpy).toHaveBeenCalledTimes(1));
    const sent = updateSpy.mock.calls[0][0];
    expect(sent.s3Region).toBe("auto");
    expect(sent.dailyHourLocal).toBe(5);
    expect(sent.s3AccessKeyId).toBeUndefined();
    expect(sent.s3SecretAccessKey).toBeUndefined();
    expect(sent.resticPassword).toBeUndefined();
    expect(flashSuccess).toHaveBeenCalledTimes(1);
  });

  it("triggers backup run via POST /api/v1/system/cloud-backup/run", async () => {
    vi.spyOn(api.system.cloudBackup, "get").mockResolvedValue(sampleStatus);
    const runSpy = vi
      .spyOn(api.system.cloudBackup, "run")
      .mockResolvedValue({ status: "started", running: true });

    render(<CloudBackupSection setError={() => {}} flashSuccess={() => {}} />);

    await waitFor(() => {
      expect(screen.getByRole("button", { name: /今すぐバックアップ|Backup Now/i })).toBeTruthy();
    });
    fireEvent.click(screen.getByRole("button", { name: /今すぐバックアップ|Backup Now/i }));

    await waitFor(() => expect(runSpy).toHaveBeenCalledTimes(1));
  });
});
