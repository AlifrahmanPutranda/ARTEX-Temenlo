import { t } from "@/i18n";

import packageJson from "../../package.json";

const currentYear = new Date().getFullYear();

export const APP_CONFIG = {
  name: "ARTEX-Temenlo",
  version: packageJson.version,
  copyright: `© ${currentYear}, ARTEX-Temenlo.`,
  meta: {
    title: t("ARTEX-Temenlo — Autonomous Penetration Testing Console"),
    description: t("Console for the LLM-driven autonomous penetration testing system"),
  },
};
