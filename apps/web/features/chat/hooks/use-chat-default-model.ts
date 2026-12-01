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

export type ChatDefaultModelControl = {
  scope: "global" | "project";
  ready: boolean;
  defaultModelName: string;
  savingModelName: string | null;
  saving: boolean;
  canSetDefault: (model: ChatModelOption) => boolean;
  getLabel: (model: ChatModelOption, isDefault: boolean) => string;
  getTooltip: (model: ChatModelOption, isDefault: boolean) => string;
  onToggleDefault: (model: ChatModelOption) => Promise<void>;
};

export function useChatDefaultModel({
  selectedPlatformModelName,
  activeProjectID,
  activeProject,
  projectsLoading,
  modelsLoading,
  disabled = false,
  lockSelectedModel,
  updateProject,
}: {
  selectedPlatformModelName: string;
  activeProjectID: string;
  activeProject: ConversationProjectDTO | null;
  projectsLoading: boolean;
  modelsLoading: boolean;
  disabled?: boolean;
  lockSelectedModel: (platformModelName: string) => void;
  updateProject: (
    projectID: string,
    payload: UpdateConversationProjectRequest,
  ) => Promise<ConversationProjectDTO | null>;
}): ChatDefaultModelControl {
  const t = useTranslations("chat.composer");
  const translateError = useLocalizedErrorMessage();
  const { settings: userSettings, loaded: userSettingsLoaded } = useUserSettings();
  const [savingModelName, setSavingModelName] = React.useState<string | null>(null);

  const normalizedProjectID = activeProjectID.trim();
  const scope: "global" | "project" = normalizedProjectID ? "project" : "global";
  const ready =
    !disabled &&
    !modelsLoading &&
    (scope === "project" ? Boolean(activeProject && !projectsLoading) : userSettingsLoaded);
  const saving = savingModelName !== null;

  const defaultModelName =
    scope === "project"
      ? (activeProject?.defaultModel.trim() ?? "")
      : (userSettings[CHAT_DEFAULT_MODEL_SETTING_KEY]?.trim() ?? "");

  // Matches SettingsChat (chat models) and ProjectDialog (platform chat models only).
  const canSetDefault = React.useCallback(
    (model: ChatModelOption) => {
      if (!ready) {
        return false;
      }
      const normalizedModelName = model.platformModelName.trim();
      if (!normalizedModelName || !model.kinds.includes("chat")) {
        return false;
      }
      if (
        scope === "project" &&
        (model.personalProviderName !== null || isPersonalModelRef(normalizedModelName))
      ) {
        return false;
      }
      return true;
    },
    [ready, scope],
  );

  const getLabel = React.useCallback(
    (_model: ChatModelOption, isDefault: boolean) => {
      if (activeProject) {
        return isDefault
          ? t("projectDefaultModelActiveLabel", { project: activeProject.name })
          : t("setProjectDefaultModelLabel", { project: activeProject.name });
      }
      return isDefault
        ? t("globalDefaultModelActiveLabel")
        : t("setGlobalDefaultModelLabel");
    },
    [activeProject, t],
  );

  const getTooltip = React.useCallback(
    (_model: ChatModelOption, isDefault: boolean) => {
      if (activeProject) {
        return isDefault
          ? t("projectDefaultModelActiveTooltip", { project: activeProject.name })
          : t("setProjectDefaultModelTooltip", { project: activeProject.name });
      }
      return isDefault
        ? t("globalDefaultModelActiveTooltip")
        : t("setGlobalDefaultModelTooltip");
    },
    [activeProject, t],
  );

  const onToggleDefault = React.useCallback(
    async (model: ChatModelOption) => {
      const targetModelName = model.platformModelName.trim();
      if (!ready || saving || !targetModelName || !canSetDefault(model)) {
        return;
      }

      const isDefault = defaultModelName === targetModelName;
      const nextDefaultModel = isDefault ? "" : targetModelName;
      const modelLabel = resolveModelOptionLabel(targetModelName);
      // Keep the current model selected in the composer even when toggling default in a new chat.
      const lockedModelName = selectedPlatformModelName.trim();
      if (lockedModelName) {
        lockSelectedModel(lockedModelName);
      }
      setSavingModelName(targetModelName);

      try {
        if (scope === "project") {
          if (!activeProject) {
            return;
          }
          const updated = await updateProject(activeProject.publicID, {
            defaultModel: nextDefaultModel,
            defaultKnowledgeBaseIDs: activeProject.defaultKnowledgeBaseIDs,
          });
          if (!updated) {
            throw new Error(t("sessionExpired"));
          }
          if (nextDefaultModel) {
            toast.success(
              t("projectDefaultModelSaved", {
                project: activeProject.name,
                model: modelLabel,
              }),
            );
          } else {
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
          toast.success(t("globalDefaultModelSaved", { model: modelLabel }));
        } else {
          toast.success(t("globalDefaultModelCleared"));
        }
      } catch (error) {
        toast.error(
          t(scope === "project" ? "projectDefaultModelSaveFailed" : "globalDefaultModelSaveFailed"),
          {
            description: translateError(error, t("retryLater")),
          },
        );
      } finally {
        setSavingModelName(null);
      }
    },
    [
      activeProject,
      canSetDefault,
      defaultModelName,
      lockSelectedModel,
      ready,
      saving,
      scope,
      selectedPlatformModelName,
      t,
      translateError,
      updateProject,
    ],
  );

  return React.useMemo(
    () => ({
      scope,
      ready,
      defaultModelName,
      savingModelName,
      saving,
      canSetDefault,
      getLabel,
      getTooltip,
      onToggleDefault,
    }),
    [
      canSetDefault,
      defaultModelName,
      getLabel,
      getTooltip,
      onToggleDefault,
      ready,
      saving,
      savingModelName,
      scope,
    ],
  );
}
