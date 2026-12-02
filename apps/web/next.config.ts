import type { NextConfig } from "next";

const allowedDevOrigins = (process.env.ALLOWED_DEV_ORIGINS ?? "")
  .split(",")
  .map((s) => s.trim())
  .filter(Boolean);

const nextConfig: NextConfig = {
  output: "export",
  ...(allowedDevOrigins.length > 0 ? { allowedDevOrigins } : {}),
  // Workspace packages ship TypeScript source; compile them with the app.
  transpilePackages: ["@deeix/core"],
  experimental: {
    useTypeScriptCli: true,
  },
  images: {
    unoptimized: true,
  },
};

export default nextConfig;
