import type { NextConfig } from "next";

const config: NextConfig = {
  output: "standalone",
  poweredByHeader: false,
  redirects: async () => [{ source: "/other-coins", destination: "/trades", permanent: false }],
};

export default config;
