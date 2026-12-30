// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client";

import { useTranslations } from "next-intl";
import { LocaleSwitcher } from "@/components/locale-switcher";

export default function AuthLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  const t = useTranslations("auth");
  return (
    <div className="flex min-h-screen">
      {/* Left: form area */}
      <div className="relative flex flex-1 items-center justify-center px-4 py-12">
        <LocaleSwitcher className="absolute right-4 top-4" />
        {children}
      </div>

      {/* Right: illustration (hidden on mobile) */}
      <div className="hidden items-center justify-center bg-gradient-to-br from-[#0a1628] to-[#1a0a2e] p-12 lg:flex lg:w-[45%]">
        <div className="max-w-md">
          <img
            src="/hero-illustration.svg"
            alt={t("illustrationAlt")}
            className="animate-float h-auto w-full"
          />
          <div className="mt-8 text-center">
            <h2 className="text-2xl font-bold text-white">
              <span className="text-blue-400">Fuse</span>
              <span className="font-light text-gray-300">One</span>
            </h2>
            <p className="mt-2 text-sm text-gray-400">
              {t("tagline")}
            </p>
          </div>
        </div>
      </div>
    </div>
  );
}
