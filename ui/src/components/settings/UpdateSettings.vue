<script setup lang="ts">
// Panel self-update is disabled in this fork (it would install an
// upstream binary). This section is intentionally static: no update
// check, no install button, no polling.
</script>

<template>
  <section class="group">
    <h2>版本更新</h2>
    <p class="faint p">本 fork 不跟随上游发布，面板自更新已禁用，避免被刷回上游原版。新版本请手动构建并部署 fork 镜像。</p>
  </section>
  <section class="group">
    <h2>在服务器上更新</h2>
    <p class="faint p">在服务器上手动部署新版 fork 镜像（备份数据库与 compose、换镜像 tag、验证心跳与会话），不要运行上游 install.sh 的 update，否则会装成上游原版。</p>
  </section>
</template>

<style scoped>
.group { display: flex; flex-direction: column; gap: 14px; padding-bottom: 32px; margin-bottom: 32px; border-bottom: 1px solid var(--border); }
.group:last-child { border-bottom: 0; }
h2 { margin: 0; font-size: 15px; font-weight: 600; }
.p { margin: -4px 0 0; font-size: 13.5px; }
</style>
