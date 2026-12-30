// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client";

import { useState, useEffect } from "react";
import { Loader2, Save } from "lucide-react";
import { toast } from "sonner";
import { Card, CardContent, CardHeader, CardTitle, CardDescription } from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useAuthStore } from "@/stores/auth-store";
import { errorMessage, portalApi } from "@/lib/api-client";

export default function SettingsPage() {
  const { user, profile, fetchProfile } = useAuthStore();
  const [readState, setReadState] = useState<"loading" | "ready" | "failed">("loading");
  const [changes, setChanges] = useState<{ display_name?: string; email?: string }>({});
  const [saving, setSaving] = useState(false);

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
      toast.error(errorMessage(err, "Failed to update profile"));
      setSaving(false);
      return;
    }

    try {
      await fetchProfile();
      setChanges({});
      toast.success("Profile updated successfully");
    } catch {
      setReadState("failed");
      toast.warning("Your changes were saved, but your profile could not be reloaded.");
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="mx-auto max-w-2xl">
      <div className="mb-8">
        <h1 className="text-2xl font-bold text-foreground">Settings</h1>
        <p className="mt-1 text-muted-foreground">
          Manage your developer profile.
        </p>
      </div>

      <Card className="shadow-[0_1px_4px_rgba(0,0,0,0.08)]">
        <CardHeader>
          <CardTitle>Profile Information</CardTitle>
          <CardDescription>
            Update your personal details.
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          {readState === "failed" && (
            <p role="alert" className="text-sm text-destructive">
              Your profile could not be loaded. Reload the page to try again.
            </p>
          )}
          <div className="space-y-2">
            <Label>Username</Label>
            <Input value={user?.username || ""} disabled className="bg-muted" />
            <p className="text-xs text-muted-foreground">
              Username cannot be changed.
            </p>
          </div>

          <div className="space-y-2">
            <Label htmlFor="display_name">Full Name</Label>
            <Input
              id="display_name"
              value={name}
              disabled={!ready || saving}
              onChange={(e) => setChanges({ ...changes, display_name: e.target.value })}
            />
          </div>

          <div className="space-y-2">
            <Label htmlFor="email">Email</Label>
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
              You can change your name and email, but you cannot clear an existing value.
            </p>
          )}
          <div className="pt-2">
            <Button onClick={handleSave} disabled={!changed || clearing || saving}>
              {saving ? (
                <span className="flex items-center gap-2">
                  <Loader2 className="h-4 w-4 animate-spin" />
                  Saving...
                </span>
              ) : (
                <span className="flex items-center gap-2">
                  <Save className="h-4 w-4" />
                  Save Changes
                </span>
              )}
            </Button>
          </div>
        </CardContent>
      </Card>
    </div>
  );
}
