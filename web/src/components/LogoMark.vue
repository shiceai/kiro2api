<!-- 标志：左边三个点（号池里的账号）汇成一个向右的箭头，号池汇成一个接口。
     颜色用主题的 primary，深色模式自动反过来。同一图形的静态版本是 public/favicon.svg 和 README 用的
     docs/assets/logo.svg、logo-dark.svg，改图形时几处一起改（PNG 图标用同样的图形重新渲染）。 -->
<template>
  <svg viewBox="0 0 32 32" aria-hidden="true">
    <rect width="32" height="32" rx="8" class="fill-primary" />
    <path
      d="M10 9.5C14 9.5 14 16 18 16M10 22.5C14 22.5 14 16 18 16M10 16H24.5M20.8 12.3 24.5 16l-3.7 3.7"
      fill="none"
      stroke-width="2.4"
      stroke-linecap="round"
      stroke-linejoin="round"
      class="stroke-primary-foreground"
    />
    <g class="fill-primary-foreground">
      <circle cx="8" cy="9.5" r="2" />
      <circle cx="8" cy="16" r="2" />
      <circle cx="8" cy="22.5" r="2" />
    </g>
  </svg>
</template>
