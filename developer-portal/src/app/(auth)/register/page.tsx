// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client";

import { useState } from "react";
import { useRouter } from "next/navigation";
import Link from "next/link";
import { Eye, EyeOff, UserPlus } from "lucide-react";
import { useTranslations } from "next-intl";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useAuthStore } from "@/stores/auth-store";
import { ApiError, errorMessage } from "@/lib/api-client";

// What the backend accepts (model.DeveloperRegistration), checked here first
// so the developer reads the reason in their own language.
const USERNAME_MIN = 3;
const USERNAME_MAX = 50;
const PASSWORD_MIN = 8;

export default function RegisterPage() {
  const router = useRouter();
  const { register } = useAuthStore();
  const t = useTranslations("register");
  const tAuth = useTranslations("auth");
  const tBrand = useTranslations("brand");

  const [form, setForm] = useState({
    full_name: "",
    email: "",
    username: "",
    password: "",
  });
  const [showPassword, setShowPassword] = useState(false);
  const [loading, setLoading] = useState(false);

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!form.full_name || !form.email || !form.username || !form.password) {
      toast.error(t("fillRequired"));
      return;
    }
    const username = form.username.trim();
    // Go validates Unicode code points. String.length counts UTF-16 code units.
    const usernameLength = Array.from(username).length;
    if (usernameLength < USERNAME_MIN || usernameLength > USERNAME_MAX) {
      toast.error(t("usernameLength", { min: USERNAME_MIN, max: USERNAME_MAX }));
      return;
    }
    if (Array.from(form.password).length < PASSWORD_MIN) {
      toast.error(t("passwordLength", { min: PASSWORD_MIN }));
      return;
    }

    setLoading(true);
    try {
      await register({ ...form, username });
      toast.success(t("created"));
      router.push("/dashboard");
    } catch (err) {
      // The backend's reasons are English and may carry internal detail:
      // show the ones the portal knows in its own words, and nothing else.
      const reason = errorMessage(err, "");
      if (err instanceof ApiError && err.status === 409 && reason === "username already taken") {
        toast.error(t("usernameTaken"));
      } else if (err instanceof ApiError && err.status === 409 && reason === "email already registered") {
        toast.error(t("emailTaken"));
      } else if (err instanceof ApiError && err.status === 400) {
        toast.error(t("checkDetails"));
      } else {
        toast.error(t("failed"));
      }
    } finally {
      setLoading(false);
    }
  };

  const update = (field: string, value: string) =>
    setForm((prev) => ({ ...prev, [field]: value }));

  return (
    <div className="w-full max-w-md">
      {/* Logo */}
      <div className="mb-8 flex items-center gap-3">
        <img src="/logo-mark.svg" alt="FuseOne" className="h-10 w-10" />
        <div>
          <div className="flex items-baseline gap-1">
            <span className="text-xl font-bold text-primary">Fuse</span>
            <span className="text-xl font-light text-foreground">One</span>
          </div>
          <p className="text-xs tracking-wider text-muted-foreground">{tBrand("developerPortal")}</p>
        </div>
      </div>

      <div className="rounded-2xl border bg-card p-8 shadow-[0_1px_4px_rgba(0,0,0,0.08)]">
        <div className="mb-6">
          <h1 className="text-2xl font-bold text-foreground">{t("title")}</h1>
          <p className="mt-1 text-sm text-muted-foreground">
            {t("subtitle")}
          </p>
        </div>

        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="space-y-2">
            <Label htmlFor="full_name">{t("fullName")}</Label>
            <Input
              id="full_name"
              placeholder={t("fullNamePlaceholder")}
              value={form.full_name}
              onChange={(e) => update("full_name", e.target.value)}
              autoFocus
            />
          </div>

          <div className="space-y-2">
            <Label htmlFor="email">{t("email")}</Label>
            <Input
              id="email"
              type="email"
              placeholder={t("emailPlaceholder")}
              value={form.email}
              onChange={(e) => update("email", e.target.value)}
            />
          </div>

          <div className="space-y-2">
            <Label htmlFor="username">{t("username")}</Label>
            <Input
              id="username"
              placeholder={t("usernamePlaceholder")}
              value={form.username}
              onChange={(e) => update("username", e.target.value)}
              autoComplete="username"
            />
          </div>

          <div className="space-y-2">
            <Label htmlFor="password">{t("password")}</Label>
            <div className="relative">
              <Input
                id="password"
                type={showPassword ? "text" : "password"}
                placeholder={t("passwordPlaceholder", { min: PASSWORD_MIN })}
                value={form.password}
                onChange={(e) => update("password", e.target.value)}
                autoComplete="new-password"
              />
              <button
                type="button"
                onClick={() => setShowPassword(!showPassword)}
                aria-label={showPassword ? tAuth("hidePassword") : tAuth("showPassword")}
                className="absolute right-3 top-1/2 -translate-y-1/2 text-muted-foreground hover:text-foreground"
              >
                {showPassword ? <EyeOff className="h-4 w-4" /> : <Eye className="h-4 w-4" />}
              </button>
            </div>
          </div>

          <Button type="submit" className="w-full" disabled={loading}>
            {loading ? (
              <span className="flex items-center gap-2">
                <span className="h-4 w-4 animate-spin rounded-full border-2 border-current border-t-transparent" />
                {t("submitting")}
              </span>
            ) : (
              <span className="flex items-center gap-2">
                <UserPlus className="h-4 w-4" />
                {t("submit")}
              </span>
            )}
          </Button>
        </form>
      </div>

      <p className="mt-6 text-center text-sm text-muted-foreground">
        {t("haveAccount")}{" "}
        <Link href="/login" className="font-medium text-primary hover:underline">
          {t("signIn")}
        </Link>
      </p>
    </div>
  );
}
