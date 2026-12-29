package ws

func HeartbeatHandler(client *Client, req *Request) (interface{}, error) {
	return "heartbeat", nil
}

func AckHandler(client *Client, req *Request) (interface{}, error) {
	Manager.RetryMessages.Delete(retryKey{UserId: client.UserId, Device: client.Device, SeqId: req.SeqId})
	return "success", nil
}
