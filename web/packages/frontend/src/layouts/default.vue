<template>
  <AppBar />
  <NavigationDrawer
    :order="display.mobile.value ? -1 : undefined"
    :drawer-items="drawerItems"
    :admin-items="adminItems" />
  <JMain>
    <div class="pa-s">
      <slot />
    </div>
  </JMain>
  <MiniVideoPlayer
    v-if="
      playbackManager.isVideo.value
    " />
</template>

<script setup lang="ts">
import type { BaseItemDto } from '@jellyfin/sdk/lib/generated-client';
import { computed, provide, ref, watch } from 'vue';
import { useTranslation } from 'i18next-vue';
import { useDisplay } from 'vuetify';
import type { AdminDrawerItem, DrawerItem } from '#/components/Layout/Navigation/NavigationDrawer.vue';
import { remote } from '#/plugins/remote/index.ts';
import { playbackManager } from '#/store/playback-manager.ts';
import { fetchIndexPage, getLibraryIcon, isSupportedCollectionType } from '#/utils/items.ts';

const { t } = useTranslation();
const display = useDisplay();
const navDrawer = ref(!display.mobile.value);

const { views } = await fetchIndexPage();

const drawerItems = computed<DrawerItem[]>(() => {
  return views.value
    .filter((view: BaseItemDto) => isSupportedCollectionType(view.CollectionType))
    .map((view: BaseItemDto) => {
      return {
        icon: getLibraryIcon(view.CollectionType),
        title: view.Name ?? '',
        to: `/library/${view.Id}`
      };
    });
});

const adminItems = computed<AdminDrawerItem[]>(() => {
  if (!remote.auth.currentUser.value?.Policy?.IsAdministrator) {
    return [];
  }

  return [
    {
      icon: 'i-mdi:tune-variant',
      title: t('finlistAdminTitle'),
      to: '/admin'
    }
  ];
});

watch(display.mobile, () => {
  navDrawer.value = !display.mobile;
});

provide('NavigationDrawer', navDrawer);
</script>
