"""The photo a doorbell takes when somebody presses the button."""

from __future__ import annotations

from datetime import datetime

from homeassistant.components.image import ImageEntity
from homeassistant.core import HomeAssistant
from homeassistant.helpers.entity_platform import AddEntitiesCallback

from . import A9ConfigEntry, A9Hub
from .api import A9Error
from .entity import A9DoorbellEntity, setup_doorbell_entities


async def async_setup_entry(
    hass: HomeAssistant, entry: A9ConfigEntry, async_add_entities: AddEntitiesCallback
) -> None:
    setup_doorbell_entities(hass, entry, async_add_entities, lambda hub, uid: [A9Visitor(hub, uid)])


class A9Visitor(A9DoorbellEntity, ImageEntity):
    _attr_translation_key = "visitor"

    def __init__(self, hub: A9Hub, uid: str) -> None:
        A9DoorbellEntity.__init__(self, hub, uid, "visitor")
        ImageEntity.__init__(self, hub.hass)

    @property
    def image_last_updated(self) -> datetime | None:
        return self.doorbell_time("photo_at")

    async def async_image(self) -> bytes | None:
        try:
            return await self.hub.client.photo(self.uid)
        except A9Error:
            return None
