<!-- membrowse-pr-comment -->
## <img src="https://membrowse.com/membrowse-logo.svg" height="24" align="top"> MemBrowse Memory Report &middot; [Explore what changed →](https://membrowse.com/public/owner/repo/commit/0123456)

> :warning: **Memory limits exceeded** - see details below

### [stm32](https://membrowse.com/public/owner/repo/stm32/0123456)
  - **FLASH**: .text +2,000 B, .rodata +48 B (+0.2%, 1,048,900 B / 1,048,576 B, total: 100% used)
  - **RAM**: .bss +2,048 B (+1.6%, 133,120 B / 196,608 B, total: 68% used)
  - **CCMRAM**: +512 B (+0.0%, 512 B)

**Limits exceeded:**
  - **Absolute limit**:
    - FLASH: 1,048,900 B (limit 1,048,576 B, exceeded by 324 B)
  - **Increase threshold**:
    - RAM: +2,048 B growth (limit 1,024 B, exceeded by 1,024 B)
  - **feature budget**:
    - FLASH: 1,048,900 B (limit 1,000,000 B, exceeded by 48,900 B)
    - RAM: 133,120 B (limit 131,072 B, exceeded by 2,048 B)

### esp32
  - **iram0_0_seg**: .iram0.text -1,234 B (-1.4%, 90,000 B / 131,072 B, total: 69% used)
  - **dram0_0_seg**: +1 B (+0.0%, 60,001 B / 180,736 B, total: 33% used)
### [alerts-only](https://membrowse.com/public/owner/repo/alerts-only/0123456)

**Limits exceeded:**
  - **flash cap**:
    - FLASH: 2,000 B (limit 1,999 B, exceeded by 1 B)


*No memory changes detected for:*
- [nrf52](https://membrowse.com/public/owner/repo/nrf52/0123456)
- rp2040

---
<sub>Catch memory regressions in CI with [MemBrowse](https://membrowse.com). Free for open source.</sub>
