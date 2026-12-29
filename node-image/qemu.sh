# shellcheck shell=bash
# machine <disk> <seed.iso> <MiB of memory> [options of QEMU, with a -netdev n0]
machine() {
    local disk=$1 seed=$2 memory=$3 cpu=(-accel "tcg,thread=multi,tb-size=256" -cpu max)
    shift 3
    [ ! -w /dev/kvm ] || cpu=(-accel kvm -cpu host)
    qemu-system-x86_64 -machine q35 "${cpu[@]}" -smp 4 -m "$memory" -display none -no-reboot \
        -drive "file=$disk,if=none,id=system,format=qcow2,cache=unsafe,discard=unmap,detect-zeroes=unmap" \
        -device virtio-blk-pci,drive=system,bootindex=1 \
        -drive "file=$seed,media=cdrom,readonly=on,format=raw" \
        -device "virtio-net-pci,netdev=n0,mac=${MAC:-52:54:00:00:00:01}" -device virtio-rng-pci "$@"
}
