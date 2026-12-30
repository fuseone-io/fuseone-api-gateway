// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client";

import { Suspense, useState } from "react";
import { useRouter, useSearchParams } from "next/navigation";
import Link from "next/link";
import { Eye, EyeOff, LogIn } from "lucide-react";
import { useTranslations } from "next-intl";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useAuthStore } from "@/stores/auth-store";
import { ApiError, errorMessage } from "@/lib/api-client";

export default function LoginPage() {
  return (
    <Suspense>
      <LoginForm />
    </Suspense>
  );
}

function LoginForm() {
  const router = useRouter();
  const searchParams = useSearchParams();
  const returnUrl = searchParams.get("returnUrl") || "/dashboard";
  const { login } = useAuthStore();
  const t = useTranslations("login");
  const tAuth = useTranslations("auth");
  const tBrand = useTranslations("brand");

  const [form, setForm] = useState({ username: "", password: "" });
  const [showPassword, setShowPassword] = useState(false);
  const [loading, setLoading] = useState(false);

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!form.username || !form.password) {
      toast.error(t("fillAll"));
      return;
    }

    setLoading(true);
    try {
      await login(form.username, form.password);
      toast.success(t("welcome"));
      router.push(returnUrl);
    } catch (err) {
      // The backend's reasons are English and may carry internal detail:
      // show the ones the portal knows in its own words, and nothing else.
      if (err instanceof ApiError && err.status === 401) {
        toast.error(errorMessage(err, "") === "account is disabled" ? t("disabled") : t("invalid"));
      } else {
        toast.error(t("failed"));
      }
    } finally {
      setLoading(false);
    }
  };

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
            <Label htmlFor="username">{t("username")}</Label>
            <Input
              id="username"
              placeholder={t("usernamePlaceholder")}
              value={form.username}
              onChange={(e) => setForm({ ...form, username: e.target.value })}
              autoComplete="username"
              autoFocus
            />
          </div>

          <div className="space-y-2">
            <Label htmlFor="password">{t("password")}</Label>
            <div className="relative">
              <Input
                id="password"
                type={showPassword ? "text" : "password"}
                placeholder={t("passwordPlaceholder")}
                value={form.password}
                onChange={(e) => setForm({ ...form, password: e.target.value })}
                autoComplete="current-password"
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
                <LogIn className="h-4 w-4" />
                {t("submit")}
              </span>
            )}
          </Button>
        </form>
      </div>

      <p className="mt-6 text-center text-sm text-muted-foreground">
        {t("noAccount")}{" "}
        <Link href="/register" className="font-medium text-primary hover:underline">
          {t("createOne")}
        </Link>
      </p>
    </div>
  );
}
