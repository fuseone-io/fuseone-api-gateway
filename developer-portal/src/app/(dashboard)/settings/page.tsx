// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client";

import { useSessionExpiry } from "@/lib/session-expiry";
import { useState, useEffect } from "react";
import { Loader2, Save } from "lucide-react";
import { useTranslations } from "next-intl";
import { toast } from "sonner";
import { Card, CardContent, CardHeader, CardTitle, CardDescription } from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useAuthStore } from "@/stores/auth-store";
import { ApiError, errorMessage, portalApi } from "@/lib/api-client";

export default function SettingsPage() {
  const { user, profile, fetchProfile } = useAuthStore();
  const [readState, setReadState] = useState<"loading" | "ready" | "failed">("loading");
  const [changes, setChanges] = useState<{ display_name?: string; email?: string }>({});
  const [saving, setSaving] = useState(false);
  const sessionExpired = useSessionExpiry();
  const t = useTranslations("settings");

  useEffect(() => {
    fetchProfile().then(() => setReadState("ready")).catch(() => setReadState("failed"));
  }, [fetchProfile]);

  const ready = readState === "ready" && !!profile;
  const name = ready ? changes.display_name ?? profile.display_name : "";
  const email = ready ? changes.email ?? profile.email ?? "" : "";
  // The backend ignores empty strings. Do not report a successful clear.
  const clearing = ready && ((!!profile.display_name && !name.trim()) || (!!profile.email && !email.trim()));
  const changed = ready && (name.trim() !== profile.display_name || email.trim() !== (profile.email ?? ""));

  const handleSave = async () => {
    if (!changed || clearing || saving) return;
    setSaving(true);
    try {
      await portalApi.updateProfile({ display_name: name.trim(), email: email.trim() });
    } catch (err) {
      if (sessionExpired(err)) return;
      const code = err instanceof ApiError ? (err.data as { error?: { code?: unknown } } | undefined)?.error?.code : undefined;
      if (err instanceof ApiError && err.status === 409 && code === "EMAIL_TAKEN") {
        toast.error(t("emailTaken"));
      } else if (err instanceof ApiError && err.status >= 500) {
        toast.error(t("saveFailed"));
      } else {
        toast.error(errorMessage(err, t("saveFailed")));
      }
      setSaving(false);
      return;
    }

    try {
      await fetchProfile();
      setChanges({});
      toast.success(t("saved"));
    } catch {
      setReadState("failed");
      toast.warning(t("reloadFailed"));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="mx-auto max-w-2xl">
      <div className="mb-8">
        <h1 className="text-2xl font-bold text-foreground">{t("title")}</h1>
        <p className="mt-1 text-muted-foreground">
          {t("subtitle")}
        </p>
      </div>

      <Card className="shadow-[0_1px_4px_rgba(0,0,0,0.08)]">
        <CardHeader>
          <CardTitle>{t("profileTitle")}</CardTitle>
          <CardDescription>
            {t("profileText")}
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          {readState === "failed" && (
            <p role="alert" className="text-sm text-destructive">
              {t("loadFailed")}
            </p>
          )}
          <div className="space-y-2">
            <Label htmlFor="username">{t("username")}</Label>
            <Input id="username" value={user?.username || ""} disabled className="bg-muted" />
            <p className="text-xs text-muted-foreground">
              {t("usernameFixed")}
            </p>
          </div>

          <div className="space-y-2">
            <Label htmlFor="display_name">{t("fullName")}</Label>
            <Input
              id="display_name"
              value={name}
              disabled={!ready || saving}
              onChange={(e) => setChanges({ ...changes, display_name: e.target.value })}
            />
          </div>

          <div className="space-y-2">
            <Label htmlFor="email">{t("email")}</Label>
            <Input
              id="email"
              type="email"
              value={email}
              disabled={!ready || saving}
              onChange={(e) => setChanges({ ...changes, email: e.target.value })}
            />
          </div>

          {clearing && (
            <p role="alert" className="text-sm text-destructive">
              {t("noClearing")}
            </p>
          )}
          <div className="pt-2">
            <Button onClick={handleSave} disabled={!changed || clearing || saving}>
              {saving ? (
                <span className="flex items-center gap-2">
                  <Loader2 className="h-4 w-4 animate-spin" />
                  {t("saving")}
                </span>
              ) : (
                <span className="flex items-center gap-2">
                  <Save className="h-4 w-4" />
                  {t("save")}
                </span>
              )}
            </Button>
          </div>
        </CardContent>
      </Card>
    </div>
  );
}
