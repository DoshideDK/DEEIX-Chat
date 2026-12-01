"use client";

import { useTranslations } from "next-intl";
import * as React from "react";
import { toast } from "sonner";

import { isPersonalModelRef, resolveModelOptionLabel } from "@/entities/model";
import {
  CHAT_DEFAULT_MODEL_SETTING_KEY,
  saveGlobalDefaultModel,
  useUserSettings,
} from "@/entities/user-settings";
import type { ChatModelOption } from "@/features/chat/types/chat-runtime";
import { useLocalizedErrorMessage } from "@/i18n/use-localized-error";
import type {
  ConversationProjectDTO,
  UpdateConversationProjectRequest,
} from "@/shared/api/conversation-types";
import { resolveAccessToken } from "@/shared/auth/resolve-access-token";

export type ChatQuickDefaultModelAction = {
  scope: "global" | "project";
  isDefault: boolean;
  saving: boolean;
  animateCheck: boolean;
  disabled: boolean;
  label: string;
  tooltip: string;
  onToggle: () => Promise<void>;
};

const CHECK_ANIMATION_DURATION_MS = 900;

export function useChatDefaultModel({
  selectedModel,
  selectedPlatformModelName,
  activeProjectID,
  activeProject,
  projectsLoading,
  modelsLoading,
  disabled,
  lockSelectedModel,
  updateProject,
}: {
  selectedModel: ChatModelOption | null;
  selectedPlatformModelName: string;
  activeProjectID: string;
  activeProject: ConversationProjectDTO | null;
  projectsLoading: boolean;
  modelsLoading: boolean;
  disabled: boolean;
  lockSelectedModel: (platformModelName: string) => void;
  updateProject: (
    projectID: string,
    payload: UpdateConversationProjectRequest,
  ) => Promise<ConversationProjectDTO | null>;
}): ChatQuickDefaultModelAction | null {
  const t = useTranslations("chat.composer");
  const translateError = useLocalizedErrorMessage();
  const { settings: userSettings, loaded: userSettingsLoaded } = useUserSettings();
  const [saving, setSaving] = React.useState(false);
  const [animateCheck, setAnimateCheck] = React.useState(false);
  const animateTimerRef = React.useRef<ReturnType<typeof setTimeout> | null>(null);

  const normalizedProjectID = activeProjectID.trim();
  const normalizedModelName = selectedPlatformModelName.trim();
  const scope: "global" | "project" = normalizedProjectID ? "project" : "global";
  const scopeKey = normalizedProjectID ? `project:${normalizedProjectID}` : "global";

  React.useEffect(() => {
    setAnimateCheck(false);
    if (animateTimerRef.current !== null) {
      clearTimeout(animateTimerRef.current);
      animateTimerRef.current = null;
    }
  }, [normalizedModelName, scopeKey]);

  React.useEffect(() => {
    return () => {
      if (animateTimerRef.current !== null) {
        clearTimeout(animateTimerRef.current);
      }
    };
  }, []);

  const triggerCheckAnimation = React.useCallback(() => {
    if (animateTimerRef.current !== null) {
      clearTimeout(animateTimerRef.current);
    }
    setAnimateCheck(true);
    animateTimerRef.current = setTimeout(() => {
      setAnimateCheck(false);
      animateTimerRef.current = null;
    }, CHECK_ANIMATION_DURATION_MS);
  }, []);

  // Matches SettingsChat (chat models) and ProjectDialog (platform chat models only).
  const canSetDefault = React.useMemo(() => {
    if (!selectedModel || !normalizedModelName) {
      return false;
    }
    if (!selectedModel.kinds.includes("chat")) {
      return false;
    }
    if (
      scope === "project" &&
      (selectedModel.personalProviderName !== null || isPersonalModelRef(normalizedModelName))
    ) {
      return false;
    }
    return true;
  }, [normalizedModelName, scope, selectedModel]);

  const ready = scope === "project" ? Boolean(activeProject && !projectsLoading) : userSettingsLoaded;
  const visible = Boolean(canSetDefault && !modelsLoading && ready);

  const currentDefaultModel = activeProject
    ? activeProject.defaultModel.trim()
    : (userSettings[CHAT_DEFAULT_MODEL_SETTING_KEY]?.trim() ?? "");
  const isDefault = Boolean(normalizedModelName) && currentDefaultModel === normalizedModelName;

  const onToggle = React.useCallback(async () => {
    if (!visible || saving || !normalizedModelName) {
      return;
    }

    const nextDefaultModel = isDefault ? "" : normalizedModelName;
    const modelLabel = resolveModelOptionLabel(normalizedModelName);
    // Keep the current model selected in the composer even when toggling off the default in a new chat.
    lockSelectedModel(normalizedModelName);
    setSaving(true);

    try {
      if (activeProject) {
        const updated = await updateProject(activeProject.publicID, {
          defaultModel: nextDefaultModel,
          defaultKnowledgeBaseIDs: activeProject.defaultKnowledgeBaseIDs,
        });
        if (!updated) {
          throw new Error(t("sessionExpired"));
        }
        if (nextDefaultModel) {
          triggerCheckAnimation();
          toast.success(
            t("projectDefaultModelSaved", {
              project: activeProject.name,
              model: modelLabel,
            }),
          );
        } else {
          setAnimateCheck(false);
          toast.success(
            t("projectDefaultModelCleared", {
              project: activeProject.name,
            }),
          );
        }
        return;
      }

      const token = await resolveAccessToken();
      if (!token) {
        throw new Error(t("sessionExpired"));
      }
      await saveGlobalDefaultModel(token, nextDefaultModel);
      if (nextDefaultModel) {
        triggerCheckAnimation();
        toast.success(t("globalDefaultModelSaved", { model: modelLabel }));
      } else {
        setAnimateCheck(false);
        toast.success(t("globalDefaultModelCleared"));
      }
    } catch (error) {
      toast.error(
        t(activeProject ? "projectDefaultModelSaveFailed" : "globalDefaultModelSaveFailed"),
        {
          description: translateError(error, t("retryLater")),
        },
      );
    } finally {
      setSaving(false);
    }
  }, [
    activeProject,
    isDefault,
    lockSelectedModel,
    normalizedModelName,
    saving,
    t,
    translateError,
    triggerCheckAnimation,
    updateProject,
    visible,
  ]);

  if (!visible) {
    return null;
  }

  const label = activeProject
    ? isDefault
      ? t("projectDefaultModelActiveLabel", { project: activeProject.name })
      : t("setProjectDefaultModelLabel", { project: activeProject.name })
    : isDefault
      ? t("globalDefaultModelActiveLabel")
      : t("setGlobalDefaultModelLabel");

  const tooltip = activeProject
    ? isDefault
      ? t("projectDefaultModelActiveTooltip", { project: activeProject.name })
      : t("setProjectDefaultModelTooltip", { project: activeProject.name })
    : isDefault
      ? t("globalDefaultModelActiveTooltip")
      : t("setGlobalDefaultModelTooltip");

  return {
    scope,
    isDefault,
    saving,
    animateCheck,
    disabled: disabled || saving,
    label,
    tooltip,
    onToggle,
  };
}
