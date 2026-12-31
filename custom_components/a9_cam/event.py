"""The button of a doorbell."""

from __future__ import annotations

from datetime import datetime, timedelta

from homeassistant.components.event import EventDeviceClass, EventEntity
from homeassistant.core import HomeAssistant, callback
from homeassistant.helpers.entity_platform import AddEntitiesCallback
from homeassistant.util import dt as dt_util

from . import A9ConfigEntry, A9Hub
from .entity import A9DoorbellEntity, setup_doorbell_entities

RING = "ring"  # the name Home Assistant expects for a doorbell
# The first press after a restart of the add-on also makes the entity. An older one is not news.
FRESH = timedelta(seconds=30)


async def async_setup_entry(
    hass: HomeAssistant, entry: A9ConfigEntry, async_add_entities: AddEntitiesCallback
) -> None:
    setup_doorbell_entities(hass, entry, async_add_entities, lambda hub, uid: [A9Ring(hub, uid)])


class A9Ring(A9DoorbellEntity, EventEntity):
    _attr_translation_key = "ring"
    _attr_device_class = EventDeviceClass.DOORBELL
    _attr_event_types = [RING]

    def __init__(self, hub: A9Hub, uid: str) -> None:
        super().__init__(hub, uid, "ring")
        self._seen: datetime | None = None

    async def async_added_to_hass(self) -> None:
        await super().async_added_to_hass()
        last = self.doorbell_time("last_ring")
        if last and dt_util.utcnow() - last < FRESH:
            self._trigger_event(RING)
        self._seen = last

    @callback
    def _handle_update(self) -> None:
        last = self.doorbell_time("last_ring")
        if last and last != self._seen:
            self._seen = last
            self._trigger_event(RING)
        super()._handle_update()
