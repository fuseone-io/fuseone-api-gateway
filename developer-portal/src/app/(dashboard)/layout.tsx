// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client";

import Link from "next/link";
import { usePathname, useRouter } from "next/navigation";
import { useEffect, useRef, useState } from "react";
import {
  LayoutDashboard,
  Layers,
  Key,
  Settings,
  LogOut,
  BookOpen,
} from "lucide-react";
import { useTranslations } from "next-intl";
import { Button } from "@/components/ui/button";
import { LocaleSwitcher } from "@/components/locale-switcher";
import { useAuthStore } from "@/stores/auth-store";
import { ApiError } from "@/lib/api-client";
import { cn } from "@/lib/utils";

const navItems = [
  { href: "/dashboard", label: "dashboard", icon: LayoutDashboard },
  { href: "/subscriptions", label: "subscriptions", icon: Layers },
  { href: "/keys", label: "keys", icon: Key },
  { href: "/settings", label: "settings", icon: Settings },
] as const;

export default function DashboardLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  const pathname = usePathname();
  const router = useRouter();
  const { isAuthenticated, user, token, logout, fetchProfile, portalAccess } = useAuthStore();
  const t = useTranslations("nav");
  const tCommon = useTranslations("common");
  const tAccess = useTranslations("access");

  // On a direct visit the server snapshot is signed out. Wait for the
  // browser to read the persisted session before deciding to redirect.
  const signingOut = useRef(false);
  const [mounted, setMounted] = useState(false);
  useEffect(() => setMounted(true), []);

  useEffect(() => {
    if (mounted && !isAuthenticated && !signingOut.current) {
      router.push(`/login?returnUrl=${encodeURIComponent(pathname)}`);
    }
  }, [mounted, isAuthenticated, pathname, router]);

  // Reading the profile tells whether the account's role gives access to
  // the portal. An expired session signs out, which asks to sign in again.
  // Any other failure is left to the page, which reports its own.
  const [checked, setChecked] = useState<{ token: string | null } | null>(null);
  useEffect(() => {
    if (!mounted || !isAuthenticated) return;
    let current = true;
    fetchProfile()
      .catch((err) => {
        if (current && err instanceof ApiError && err.status === 401) logout();
      })
      .finally(() => {
        if (current) setChecked({ token });
      });
    return () => {
      current = false;
    };
  }, [mounted, isAuthenticated, token, fetchProfile, logout]);

  const signOut = () => {
    signingOut.current = true;
    logout();
    router.push("/");
  };

  if (!mounted || !isAuthenticated) return null;

  if (portalAccess === "denied") {
    return (
      <main className="flex min-h-screen items-center justify-center bg-muted/20 p-6">
        <div className="w-full min-w-0 max-w-md rounded-2xl border bg-card p-5 sm:p-8 text-center shadow-[0_1px_4px_rgba(0,0,0,0.08)]">
          <h1 className="text-xl font-semibold text-foreground">{tAccess("title")}</h1>
          <p className="mt-2 text-sm text-muted-foreground">{tAccess("text")}</p>
          <div className="mt-6 flex flex-wrap items-center justify-center gap-3">
            <LocaleSwitcher />
            <Button variant="outline" asChild>
              <Link href="/apis">{tCommon("browseApis")}</Link>
            </Button>
            <Button onClick={signOut}>{tCommon("signOut")}</Button>
          </div>
        </div>
      </main>
    );
  }

  return (
    <div className="flex min-h-screen">
      {/* Sidebar */}
      <aside className="hidden w-64 flex-col border-r bg-sidebar text-sidebar-foreground lg:flex">
        {/* Logo */}
        <div className="flex h-16 items-center gap-3 border-b border-sidebar-border px-6">
          <img src="/logo-mark.svg" alt="FuseOne" className="h-8 w-8" />
          <div className="flex items-baseline gap-1">
            <span className="text-base font-bold text-blue-400">Fuse</span>
            <span className="text-base font-light text-gray-300">One</span>
          </div>
        </div>

        {/* Navigation */}
        <nav className="flex-1 space-y-1 px-3 py-4">
          {navItems.map((item) => (
            <Link
              key={item.href}
              href={item.href}
              className={cn(
                "flex items-center gap-3 rounded-lg px-3 py-2.5 text-sm font-medium transition-colors",
                pathname === item.href
                  ? "bg-sidebar-accent text-sidebar-accent-foreground"
                  : "text-sidebar-muted-foreground hover:bg-sidebar-accent/50 hover:text-sidebar-foreground"
              )}
            >
              <item.icon className="h-4 w-4" />
              {t(item.label)}
            </Link>
          ))}

          <div className="my-3 h-px bg-sidebar-border" />

          <Link
            href="/apis"
            className="flex items-center gap-3 rounded-lg px-3 py-2.5 text-sm font-medium text-sidebar-muted-foreground transition-colors hover:bg-sidebar-accent/50 hover:text-sidebar-foreground"
          >
            <BookOpen className="h-4 w-4" />
            {t("catalog")}
          </Link>
        </nav>

        {/* User */}
        <div className="border-t border-sidebar-border p-4">
          <div className="mb-3 flex items-start justify-between gap-2 text-sm">
            <div className="min-w-0">
              <p className="truncate font-medium text-sidebar-foreground">
                {user?.full_name || user?.username}
              </p>
              <p className="truncate text-xs text-sidebar-muted-foreground">{user?.email}</p>
            </div>
            <LocaleSwitcher className="shrink-0 text-sidebar-muted-foreground hover:text-sidebar-foreground" />
          </div>
          <Button
            variant="ghost"
            size="sm"
            className="w-full justify-start text-sidebar-muted-foreground hover:text-sidebar-foreground"
            onClick={signOut}
          >
            <LogOut className="mr-2 h-4 w-4" />
            {tCommon("signOut")}
          </Button>
        </div>
      </aside>

      {/* Mobile header */}
      <div className="flex min-w-0 flex-1 flex-col">
        <header className="flex h-16 items-center justify-between border-b bg-background px-4 lg:hidden">
          <Link href="/dashboard" className="flex items-center gap-2">
            <img src="/logo-mark.svg" alt="FuseOne" className="h-7 w-7" />
            <span className="text-sm font-bold text-primary">FuseOne</span>
          </Link>
          <div className="flex items-center gap-2">
            <span className="text-sm text-muted-foreground">{user?.username}</span>
            <LocaleSwitcher />
            <Button
              variant="ghost"
              size="sm"
              aria-label={tCommon("signOut")}
              onClick={signOut}
            >
              <LogOut className="h-4 w-4" />
            </Button>
          </div>
        </header>

        {/* Mobile nav */}
        <nav className="flex gap-1 overflow-x-auto border-b bg-background px-2 py-1 lg:hidden">
          {navItems.map((item) => (
            <Link
              key={item.href}
              href={item.href}
              className={cn(
                "flex items-center gap-1.5 whitespace-nowrap rounded-md px-3 py-2 text-xs font-medium transition-colors",
                pathname === item.href
                  ? "bg-primary/10 text-primary"
                  : "text-muted-foreground hover:bg-muted"
              )}
            >
              <item.icon className="h-3.5 w-3.5" />
              {t(item.label)}
            </Link>
          ))}
        </nav>

        {/* Content */}
        <main className="flex-1 bg-muted/20 p-6 lg:p-8">{checked && checked.token === token ? children : null}</main>
      </div>
    </div>
  );
}
