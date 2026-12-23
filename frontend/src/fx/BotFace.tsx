import { BotAvatar } from "bot-avatars";

import { useScheme } from "./core";

export type BotRole = "hunter" | "verifier";

export interface BotFaceProps {
  role: BotRole;
  working?: boolean;
  size?: number;
  className?: string;
}

const roleColor: Record<BotRole, string> = { hunter: "#ff9f43", verifier: "#5cc8ff" };
const roleLabel: Record<BotRole, string> = { hunter: "狩猎者 Hunter", verifier: "证伪者 Verifier" };

/**
 * BotFace：多智能体对抗盲复核的两枚动态微头像。
 * 狩猎者用机械体（琥珀），独立证伪者用异形体（冰青），一眼分清谁在主张、谁在证伪。
 */
export function BotFace({ role, working = false, size = 44, className }: BotFaceProps) {
  const scheme = useScheme();
  return (
    <BotAvatar
      type={role === "hunter" ? "mech" : "alien"}
      state={working ? "working" : "default"}
      size={size}
      color={roleColor[role]}
      shading="plastic"
      face="mouth"
      interactive={false}
      theme={scheme}
      {...(className === undefined ? {} : { className })}
      aria-label={`${roleLabel[role]}，${working ? "工作中" : "待命"}`}
    />
  );
}
