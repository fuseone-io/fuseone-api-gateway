// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";
import { useState } from "react";
import { Menu, X, LogIn, UserPlus } from "lucide-react";
import { useTranslations } from "next-intl";
import { Button } from "@/components/ui/button";
import { LocaleSwitcher } from "@/components/locale-switcher";
import { cn } from "@/lib/utils";
import { useAuthStore } from "@/stores/auth-store";

const publicLinks = [
  { href: "/", label: "home" },
  { href: "/apis", label: "catalog" },
] as const;

const authLinks = [
  { href: "/dashboard", label: "dashboard" },
  { href: "/subscriptions", label: "subscriptions" },
  { href: "/keys", label: "keys" },
] as const;

export function PortalNav() {
  const pathname = usePathname();
  const { isAuthenticated, user, logout } = useAuthStore();
  const [mobileOpen, setMobileOpen] = useState(false);
  const t = useTranslations("nav");
  const tCommon = useTranslations("common");
  const tBrand = useTranslations("brand");

  const links = isAuthenticated ? [...publicLinks, ...authLinks] : publicLinks;

  return (
    <header className="sticky top-0 z-50 border-b border-border/50 bg-background/80 backdrop-blur-xl">
      <div className="mx-auto flex h-16 max-w-7xl items-center justify-between px-4 sm:px-6 lg:px-8">
        {/* Logo */}
        <Link href="/" className="flex shrink-0 items-center gap-3">
          <img src="/logo-mark.svg" alt="FuseOne" className="h-8 w-8" />
          <div className="flex items-baseline gap-1.5">
            <span className="text-lg font-bold text-primary">Fuse</span>
            <span className="text-lg font-light text-foreground">One</span>
            <span className="ml-1.5 hidden text-[10px] font-medium tracking-[0.2em] text-muted-foreground sm:inline">
              {tBrand("portal")}
            </span>
          </div>
        </Link>

        {/* Desktop navigation */}
        <nav className="hidden items-center gap-1 lg:flex">
          {links.map((link) => (
            <Link
              key={link.href}
              href={link.href}
              className={cn(
                "rounded-md px-3 py-2 text-sm font-medium transition-colors",
                pathname === link.href
                  ? "bg-primary/10 text-primary"
                  : "text-muted-foreground hover:bg-muted hover:text-foreground"
              )}
            >
              {t(link.label)}
            </Link>
          ))}
        </nav>

        {/* Desktop actions */}
        <div className="hidden items-center gap-3 lg:flex">
          <LocaleSwitcher />
          {isAuthenticated ? (
            <div className="flex items-center gap-3">
              <span className="max-w-28 truncate text-sm text-muted-foreground xl:max-w-48">
                {user?.full_name || user?.username}
              </span>
              <Button variant="ghost" size="sm" onClick={logout}>
                {tCommon("signOut")}
              </Button>
            </div>
          ) : (
            <>
              <Button variant="ghost" size="sm" asChild>
                <Link href="/login">
                  <LogIn className="mr-2 h-4 w-4" />
                  {tCommon("signIn")}
                </Link>
              </Button>
              <Button size="sm" asChild>
                <Link href="/register">
                  <UserPlus className="mr-2 h-4 w-4" />
                  {tCommon("getStarted")}
                </Link>
              </Button>
            </>
          )}
        </div>

        {/* Mobile menu button */}
        <div className="flex items-center gap-1 lg:hidden">
          <LocaleSwitcher />
          <button
            className="rounded-md p-2"
            aria-label={mobileOpen ? t("closeMenu") : t("openMenu")}
            aria-expanded={mobileOpen}
            onClick={() => setMobileOpen(!mobileOpen)}
          >
            {mobileOpen ? <X className="h-5 w-5" /> : <Menu className="h-5 w-5" />}
          </button>
        </div>
      </div>

      {/* Mobile menu */}
      {mobileOpen && (
        <div className="border-t bg-background px-4 pb-4 pt-2 lg:hidden">
          <nav className="flex flex-col gap-1">
            {links.map((link) => (
              <Link
                key={link.href}
                href={link.href}
                onClick={() => setMobileOpen(false)}
                className={cn(
                  "rounded-md px-3 py-2.5 text-sm font-medium transition-colors",
                  pathname === link.href
                    ? "bg-primary/10 text-primary"
                    : "text-muted-foreground hover:bg-muted"
                )}
              >
                {t(link.label)}
              </Link>
            ))}
          </nav>
          <div className="mt-3 flex flex-col gap-2 border-t pt-3">
            {isAuthenticated ? (
              <Button variant="ghost" size="sm" onClick={() => { logout(); setMobileOpen(false); }}>
                {tCommon("signOut")}
              </Button>
            ) : (
              <>
                <Button variant="ghost" size="sm" asChild>
                  <Link href="/login" onClick={() => setMobileOpen(false)}>{tCommon("signIn")}</Link>
                </Button>
                <Button size="sm" asChild>
                  <Link href="/register" onClick={() => setMobileOpen(false)}>{tCommon("getStarted")}</Link>
                </Button>
              </>
            )}
          </div>
        </div>
      )}
    </header>
  );
}
