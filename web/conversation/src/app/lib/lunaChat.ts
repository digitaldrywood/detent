import {
  AUTO_PREFERENCE,
  type PreferenceChoices,
  type TurnPreferences,
} from "../../contracts/index.ts";

function hasLunaCoordinator(choices: PreferenceChoices | undefined): boolean {
  return choices?.models.some((choice) => choice.id === "gpt-6-luna" && choice.provider === "openai") ?? false;
}

export function generalChatChoices(choices: PreferenceChoices | undefined): PreferenceChoices | undefined {
  if (choices === undefined || !hasLunaCoordinator(choices)) return choices;
  return {
    ...choices,
    models: choices.models.filter((choice) => choice.id === AUTO_PREFERENCE || choice.id === "gpt-6-luna"),
    efforts: choices.efforts.filter((choice) => [AUTO_PREFERENCE, "low", "medium"].includes(choice.id)),
  };
}

export function linkedChatChoices(choices: PreferenceChoices | undefined): PreferenceChoices | undefined {
  if (choices === undefined || !hasLunaCoordinator(choices)) return choices;
  return { ...choices, models: choices.models.filter((choice) => choice.id !== "gpt-6-luna") };
}

export function generalChatPreferences(preferences: TurnPreferences, choices: PreferenceChoices | undefined): TurnPreferences {
  if (!hasLunaCoordinator(choices)) return preferences;
  return {
    ...preferences,
    model: [AUTO_PREFERENCE, "gpt-6-luna"].includes(preferences.model) ? preferences.model : AUTO_PREFERENCE,
    reasoning_effort: [AUTO_PREFERENCE, "low", "medium"].includes(preferences.reasoning_effort)
      ? preferences.reasoning_effort
      : AUTO_PREFERENCE,
  };
}
