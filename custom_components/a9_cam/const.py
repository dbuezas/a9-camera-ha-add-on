"""Constants for the A9 Camera integration."""

DOMAIN = "a9_cam"
DEFAULT_PORT = 80
SIGNAL_DEVICE = f"{DOMAIN}_device_{{}}"  # format with the camera UID
SIGNAL_NEW_DEVICE = f"{DOMAIN}_new_device"
SIGNAL_NEW_DOORBELL = f"{DOMAIN}_new_doorbell"
