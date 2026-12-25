"""Shows when the camera sends video, and motion alerts of newer firmware."""

from __future__ import annotations

from datetime import datetime, timedelta

from homeassistant.components.binary_sensor import BinarySensorDeviceClass, BinarySensorEntity
from homeassistant.const import EntityCategory
from homeassistant.core import HomeAssistant, callback
from homeassistant.helpers.entity_platform import AddEntitiesCallback
from homeassistant.helpers.event import async_call_later
from homeassistant.util import dt as dt_util

from . import A9ConfigEntry, A9Hub
from .entity import A9Entity, setup_platform_entities

# an alert has no end, so motion stays on this long after the last one
MOTION_HOLD = timedelta(seconds=30)


async def async_setup_entry(
    hass: HomeAssistant, entry: A9ConfigEntry, async_add_entities: AddEntitiesCallback
) -> None:
    setup_platform_entities(
        hass, entry, async_add_entities, lambda hub, uid: [A9Streaming(hub, uid), A9Motion(hub, uid)]
    )


class A9Streaming(A9Entity, BinarySensorEntity):
    _attr_translation_key = "streaming"
    _attr_device_class = BinarySensorDeviceClass.RUNNING
    _attr_entity_category = EntityCategory.DIAGNOSTIC

    def __init__(self, hub: A9Hub, uid: str) -> None:
        super().__init__(hub, uid, "streaming")

    @property
    def is_on(self) -> bool:
        return bool(self.state_data.get("streaming"))


class A9Motion(A9Entity, BinarySensorEntity):
    """On for MOTION_HOLD after each alert the camera sends (firmware 2026 and later)."""

    _attr_device_class = BinarySensorDeviceClass.MOTION

    def __init__(self, hub: A9Hub, uid: str) -> None:
        super().__init__(hub, uid, "motion")
        self._cancel_off = None

    def _last_alert(self) -> datetime | None:
        value = self.state_data.get("last_alert")
        return dt_util.parse_datetime(value) if value else None

    @property
    def is_on(self) -> bool:
        last = self._last_alert()
        return last is not None and dt_util.utcnow() - last < MOTION_HOLD

    async def async_added_to_hass(self) -> None:
        await super().async_added_to_hass()
        self._schedule_off()

    @callback
    def _handle_update(self) -> None:
        super()._handle_update()
        self._schedule_off()

    @callback
    def _schedule_off(self) -> None:
        """Write the state again when the hold time of the last alert ends."""
        if self._cancel_off:
            self._cancel_off()
            self._cancel_off = None
        last = self._last_alert()
        if last is None:
            return
        left = (last + MOTION_HOLD - dt_util.utcnow()).total_seconds()
        if left > 0:
            self._cancel_off = async_call_later(self.hass, left + 0.1, self._off)

    @callback
    def _off(self, _now: datetime) -> None:
        self._cancel_off = None
        self.async_write_ha_state()

    async def async_will_remove_from_hass(self) -> None:
        if self._cancel_off:
            self._cancel_off()
