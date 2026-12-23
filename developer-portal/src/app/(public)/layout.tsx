// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { PortalNav } from "@/components/portal-nav";
import { Footer } from "@/components/landing/footer";

export default function PublicLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  return (
    <div className="flex min-h-screen flex-col">
      <PortalNav />
      <main className="flex-1">{children}</main>
      <Footer />
    </div>
  );
}
