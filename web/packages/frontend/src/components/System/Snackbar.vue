<template>
  <VSnackbar
    v-model="model"
    :color="state.color"
    :timeout="state.timeout"
    location="bottom left"
    eager>
    {{ state.message }}
    <template
      v-if="state.actionLabel && state.onAction"
      #actions>
      <VBtn
        variant="text"
        @click="handleAction">
        {{ state.actionLabel }}
      </VBtn>
    </template>
  </VSnackbar>
</template>

<script lang="ts">
import { reactive, computed } from 'vue';

export interface SnackbarOptions {
  actionLabel?: string;
  onAction?: () => void;
  timeout?: number;
}

interface SnackbarState extends SnackbarOptions {
  message: string;
  color: string;
}

const DEFAULT_SNACKBAR_TIMEOUT = 5000;

const state = reactive<SnackbarState>({
  message: '',
  color: '',
  actionLabel: undefined,
  onAction: undefined,
  timeout: DEFAULT_SNACKBAR_TIMEOUT
});

/**
 * Display a notification to the user using a snackbar message located at
 * the bottom left of the frontend
 */
export function useSnackbar(
  message: string,
  color: string,
  options?: SnackbarOptions
): void {
  state.color = color;
  state.message = message;
  state.actionLabel = options?.actionLabel;
  state.onAction = options?.onAction;
  state.timeout = options?.timeout ?? DEFAULT_SNACKBAR_TIMEOUT;
}
</script>

<script setup lang="ts">
const model = computed({
  get: () => state.message !== '',
  set(newValue) {
    if (newValue) {
      return;
    }

    state.message = '';
    state.color = '';
    state.actionLabel = undefined;
    state.onAction = undefined;
    state.timeout = DEFAULT_SNACKBAR_TIMEOUT;
  }
});

/**
 * Invokes the snackbar action callback when clicked
 */
function handleAction(): void {
  const action = state.onAction;

  action?.();
}
</script>
