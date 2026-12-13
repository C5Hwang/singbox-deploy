<script setup lang="ts">
import { computed } from "vue";

// A relay's cutoff, as a chip beside the node's other facts: how much of its
// quota the node may use before it stops carrying other nodes' clients. It is
// drawn only for a node that relays, and it takes the tones the sample stamp
// uses for health: green while the node is under the cutoff and relaying, amber
// once it is at it, which is the moment its landing nodes went back to being
// reached directly.
const props = defineProps<{
  // The cutoff, as a percentage of the node's quota.
  cutoff: number;
  // Whether the node's fullest quota has reached it.
  reached: boolean;
}>();

const title = computed(() =>
  props.reached
    ? `Relay traffic ratio ${props.cutoff}% reached: relaying is off`
    : `Relay traffic ratio: ${props.cutoff}%`,
);
</script>

<template>
  <span class="stamp-chip" :class="reached ? 'aging' : 'fresh'" :title="title">
    <!-- The route a relay is: this node, an arrow, the node behind it. -->
    <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
      <circle cx="3" cy="8" r="1.6" />
      <path d="M7 8h7M11 5l3 3-3 3" />
    </svg>
    <span class="stamp-label">{{ reached ? "relay off at" : "relay until" }}</span>
    <strong class="stamp-value">{{ cutoff }}%</strong>
  </span>
</template>
